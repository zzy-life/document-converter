package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	tempDir               = "./tmp"
	multipartMemory       = 1 << 20
	conversionOutputLimit = 64 << 10
	fontOutputLimit       = 4 << 20
	requestReadTimeout    = 120 * time.Second
	responseWriteWindow   = 60 * time.Second
	fontQueryTimeout      = 5 * time.Second
)

type config struct {
	maxConcurrent     int
	conversionTimeout time.Duration
	maxUploadSize     int64
}

func loadConfig() (config, error) {
	cfg := config{
		maxConcurrent:     1,
		conversionTimeout: 120 * time.Second,
		maxUploadSize:     50 << 20,
	}

	if value := os.Getenv("MAX_CONCURRENT_CONVERSIONS"); value != "" {
		n, err := strconv.Atoi(value)
		if err != nil || n <= 0 {
			return config{}, fmt.Errorf("MAX_CONCURRENT_CONVERSIONS must be a positive integer")
		}
		cfg.maxConcurrent = n
	}
	if value := os.Getenv("CONVERSION_TIMEOUT"); value != "" {
		duration, err := time.ParseDuration(value)
		if err != nil || duration <= 0 || duration > time.Duration(1<<63-1)-requestReadTimeout-responseWriteWindow {
			return config{}, fmt.Errorf("CONVERSION_TIMEOUT must be a positive duration within the HTTP timeout range")
		}
		cfg.conversionTimeout = duration
	}
	if value := os.Getenv("MAX_UPLOAD_SIZE_MB"); value != "" {
		mb, err := strconv.ParseInt(value, 10, 64)
		if err != nil || mb <= 0 || mb > (1<<63-1)/(1<<20) {
			return config{}, fmt.Errorf("MAX_UPLOAD_SIZE_MB must be a positive integer within the supported size range")
		}
		cfg.maxUploadSize = mb << 20
	}
	return cfg, nil
}

type conversionServer struct {
	config          config
	tempDir         string
	conversionSlots chan struct{}
	fontSlots       chan struct{}
	commandContext  func(context.Context, string, ...string) *exec.Cmd
	activeMu        sync.Mutex
	activeDirs      map[string]bool
}

func newConversionServer(cfg config, dir string) *conversionServer {
	return &conversionServer{
		config:          cfg,
		tempDir:         dir,
		conversionSlots: make(chan struct{}, cfg.maxConcurrent),
		fontSlots:       make(chan struct{}, 1),
		commandContext:  exec.CommandContext,
		activeDirs:      make(map[string]bool),
	}
}

func main() {
	cfg, err := loadConfig()
	if err != nil {
		log.Fatal(err)
	}
	root, err := filepath.Abs(tempDir)
	if err != nil {
		log.Fatal("Failed to resolve temp directory: ", err)
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		log.Fatal("Failed to create temp directory: ", err)
	}

	service := newConversionServer(cfg, root)
	go service.cleanupOldFiles(time.Hour)

	mux := http.NewServeMux()
	mux.HandleFunc("/", handleHealthCheck)
	mux.HandleFunc("/convert/to-pdf", service.handleConvert)
	mux.HandleFunc("/convert/to-docx", service.handleDocToDocx)
	mux.HandleFunc("/fonts", service.handleFonts)
	mux.HandleFunc("/fonts/match", service.handleFontMatch)

	server := &http.Server{
		Addr:              ":5000",
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       requestReadTimeout,
		WriteTimeout:      requestReadTimeout + cfg.conversionTimeout + responseWriteWindow,
		IdleTimeout:       60 * time.Second,
	}
	log.Printf("Starting server on :5000 (concurrency=%d, conversion_timeout=%s, max_upload_bytes=%d)",
		cfg.maxConcurrent, cfg.conversionTimeout, cfg.maxUploadSize)
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal("Server failed: ", err)
	}
}

func handleHealthCheck(w http.ResponseWriter, r *http.Request) {
	w.Write([]byte("OK"))
}

// pdfFilter returns the LibreOffice PDF export filter for the given file extension.
func pdfFilter(ext string) (string, bool) {
	switch ext {
	case ".doc", ".docx", ".odt", ".rtf", ".md":
		return "writer_pdf_Export", true
	case ".xls", ".xlsx", ".ods", ".csv":
		return "calc_pdf_Export", true
	case ".ppt", ".pptx", ".odp":
		return "impress_pdf_Export", true
	default:
		return "", false
	}
}

func (s *conversionServer) handleConvert(w http.ResponseWriter, r *http.Request) {
	s.handleConversion(w, r, ".pdf")
}

func (s *conversionServer) handleDocToDocx(w http.ResponseWriter, r *http.Request) {
	s.handleConversion(w, r, ".docx")
}

func (s *conversionServer) handleConversion(w http.ResponseWriter, r *http.Request, outputExt string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		w.Header().Set("Connection", "close")
		http.Error(w, "Only POST method is allowed", http.StatusMethodNotAllowed)
		return
	}

	// ParseMultipartForm also parses URL-encoded forms; reject those before reading them.
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/form-data" {
		w.Header().Set("Connection", "close")
		http.Error(w, "Content-Type must be multipart/form-data", http.StatusBadRequest)
		return
	}

	// Reserve capacity before reading uploads, and keep it until download and cleanup finish.
	select {
	case s.conversionSlots <- struct{}{}:
		defer func() { <-s.conversionSlots }()
	default:
		// Do not wait for a slow HTTP/1.x upload to drain before rejecting it.
		w.Header().Set("Connection", "close")
		http.Error(w, "Conversion capacity reached; retry later", http.StatusServiceUnavailable)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, s.config.maxUploadSize)
	if r.ContentLength > s.config.maxUploadSize {
		w.Header().Set("Connection", "close")
		http.Error(w, "Upload request exceeds the configured size limit", http.StatusRequestEntityTooLarge)
		return
	}
	defer func() {
		if r.MultipartForm != nil {
			if err := r.MultipartForm.RemoveAll(); err != nil {
				log.Printf("Failed to remove multipart temporary files: %v", err)
			}
		}
	}()
	parseErr := r.ParseMultipartForm(multipartMemory)
	if parseErr == nil {
		// Multipart parsing stops at its final boundary; include any trailing body in the limit.
		_, parseErr = io.Copy(io.Discard, r.Body)
	}
	if parseErr != nil {
		w.Header().Set("Connection", "close")
		var sizeErr *http.MaxBytesError
		var timeoutErr net.Error
		if errors.As(parseErr, &sizeErr) {
			http.Error(w, "Upload request exceeds the configured size limit", http.StatusRequestEntityTooLarge)
		} else if errors.As(parseErr, &timeoutErr) && timeoutErr.Timeout() {
			// A read deadline may also cancel Request.Context; preserve the actual timeout status.
			http.Error(w, "Upload timed out", http.StatusRequestTimeout)
		} else if r.Context().Err() == nil {
			http.Error(w, "Failed to read uploaded file", http.StatusBadRequest)
		}
		return
	}

	file, header, err := r.FormFile("file")
	if err != nil {
		http.Error(w, "Failed to read uploaded file", http.StatusBadRequest)
		return
	}
	defer func() {
		if file != nil {
			file.Close()
		}
	}()

	ext := filepath.Ext(header.Filename)
	filter := "MS Word 2007 XML"
	contentType := "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	if outputExt == ".pdf" {
		ext = strings.ToLower(ext)
		var ok bool
		filter, ok = pdfFilter(ext)
		if !ok {
			http.Error(w, "Unsupported file type: "+ext, http.StatusBadRequest)
			return
		}
		contentType = "application/pdf"
	} else if ext != ".doc" {
		http.Error(w, "Only .doc files are supported", http.StatusBadRequest)
		return
	}
	if r.Context().Err() != nil {
		return
	}

	workDir, err := s.createWorkDir()
	if err != nil {
		log.Printf("Failed to create task directory: %v", err)
		http.Error(w, "Failed to create temporary directory", http.StatusInternalServerError)
		return
	}
	defer s.removeWorkDir(workDir)

	inputPath := filepath.Join(workDir, "input"+ext)
	input, err := os.Create(inputPath)
	if err != nil {
		http.Error(w, "Failed to create temporary file", http.StatusInternalServerError)
		return
	}
	_, copyErr := io.Copy(input, file)
	closeErr := input.Close()
	uploadCloseErr := file.Close()
	file = nil
	if copyErr != nil || closeErr != nil || uploadCloseErr != nil {
		http.Error(w, "Failed to save uploaded file", http.StatusInternalServerError)
		return
	}

	profileDir := filepath.Join(workDir, "profile")
	if err := os.Mkdir(profileDir, 0700); err != nil {
		http.Error(w, "Failed to create LibreOffice profile", http.StatusInternalServerError)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.config.conversionTimeout)
	defer cancel()
	cmd := s.commandContext(ctx, "soffice", "-env:UserInstallation="+fileURI(profileDir),
		"--headless", "--convert-to", strings.TrimPrefix(outputExt, ".")+":"+filter,
		inputPath, "--outdir", workDir)
	cmd.Dir = workDir
	cmd.Env = append(cmd.Environ(), "TMPDIR="+workDir, "TMP="+workDir, "TEMP="+workDir)
	output := &limitedBuffer{limit: conversionOutputLimit}
	cmd.Stdout = output
	cmd.Stderr = output
	err = runProcess(ctx, cmd)
	if ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			log.Printf("Conversion timed out (task=%s, format=%s)", filepath.Base(workDir), ext)
			http.Error(w, "Conversion timed out", http.StatusGatewayTimeout)
		}
		return
	}
	if err != nil {
		log.Printf("Conversion failed (task=%s): %v; output=%q; truncated=%t",
			filepath.Base(workDir), err, output.data, output.truncated)
		http.Error(w, "Failed to convert file", http.StatusInternalServerError)
		return
	}

	converted, err := os.Open(filepath.Join(workDir, "input"+outputExt))
	if err != nil {
		log.Printf("Failed to open converted file (task=%s): %v", filepath.Base(workDir), err)
		http.Error(w, "Failed to read converted file", http.StatusInternalServerError)
		return
	}
	defer converted.Close()

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", `attachment; filename="output`+outputExt+`"`)
	if _, err := io.Copy(w, converted); err != nil {
		// Headers may already be sent; do not append an error message to the document.
		log.Printf("Failed to write converted file (task=%s): %v", filepath.Base(workDir), err)
	}
}

func fileURI(path string) string {
	path = filepath.ToSlash(path)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return (&url.URL{Scheme: "file", Path: path}).String()
}

// limitedBuffer drains command output without retaining unbounded data in memory.
// os/exec serializes writes when Stdout and Stderr refer to the same writer.
type limitedBuffer struct {
	limit     int
	data      []byte
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	remaining := b.limit - len(b.data)
	if len(p) > remaining {
		b.data = append(b.data, p[:remaining]...)
		b.truncated = true
	} else {
		b.data = append(b.data, p...)
	}
	return len(p), nil
}

func (s *conversionServer) createWorkDir() (string, error) {
	// Share the lock with the sweeper so a newly created directory cannot be removed.
	s.activeMu.Lock()
	defer s.activeMu.Unlock()
	dir, err := os.MkdirTemp(s.tempDir, "convert-")
	if err == nil {
		s.activeDirs[dir] = true
	}
	return dir, err
}

func (s *conversionServer) removeWorkDir(dir string) {
	s.activeMu.Lock()
	defer s.activeMu.Unlock()
	if err := os.RemoveAll(dir); err != nil {
		log.Printf("Failed to remove task directory %s: %v", dir, err)
	}
	delete(s.activeDirs, dir)
}

func (s *conversionServer) cleanupOldFiles(maxAge time.Duration) {
	s.cleanupExpiredFiles(time.Now(), maxAge)
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for now := range ticker.C {
		s.cleanupExpiredFiles(now, maxAge)
	}
}

func (s *conversionServer) cleanupExpiredFiles(now time.Time, maxAge time.Duration) {
	entries, err := os.ReadDir(s.tempDir)
	if err != nil {
		log.Printf("Failed to read temp directory: %v", err)
		return
	}
	for _, entry := range entries {
		// Only this service's task directories and legacy flat files are eligible.
		if entry.IsDir() && !strings.HasPrefix(entry.Name(), "convert-") {
			continue
		}
		path := filepath.Join(s.tempDir, entry.Name())
		s.activeMu.Lock()
		if !s.activeDirs[path] {
			info, err := entry.Info()
			if err == nil && now.Sub(info.ModTime()) > maxAge {
				if err := os.RemoveAll(path); err != nil {
					log.Printf("Failed to remove stale temporary path %s: %v", path, err)
				}
			}
		}
		s.activeMu.Unlock()
	}
}

type fontInfo struct {
	Family string `json:"family"`
	Style  string `json:"style"`
}

func (s *conversionServer) handleFonts(w http.ResponseWriter, r *http.Request) {
	s.handleFontQuery(w, r, "fc-list")
}

func (s *conversionServer) handleFontMatch(w http.ResponseWriter, r *http.Request) {
	s.handleFontQuery(w, r, "fc-match")
}

func (s *conversionServer) handleFontQuery(w http.ResponseWriter, r *http.Request, tool string) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "Only GET method is allowed", http.StatusMethodNotAllowed)
		return
	}
	args := []string{"-f", "%{family[0]}\t%{style[0]}\n"}
	name := ""
	if tool == "fc-match" {
		rawName := r.URL.Query().Get("name")
		name = strings.TrimSpace(rawName)
		if name == "" || len(rawName) > 256 || !utf8.ValidString(rawName) || strings.IndexFunc(rawName, unicode.IsControl) >= 0 {
			http.Error(w, "name must be a non-empty UTF-8 font family of at most 256 bytes without control characters", http.StatusBadRequest)
			return
		}
		args = append(args, escapeFontFamily(name))
	}

	select {
	case s.fontSlots <- struct{}{}:
		defer func() { <-s.fontSlots }()
	default:
		http.Error(w, "Font query capacity reached; retry later", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), fontQueryTimeout)
	defer cancel()
	cmd := s.commandContext(ctx, tool, args...)
	stdout := &limitedBuffer{limit: fontOutputLimit}
	stderr := &limitedBuffer{limit: 16 << 10}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := runProcess(ctx, cmd)
	if ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			http.Error(w, "Font query timed out", http.StatusGatewayTimeout)
		}
		return
	}
	if err != nil {
		log.Printf("%s failed: %v; stderr=%q; truncated=%t", tool, err, stderr.data, stderr.truncated)
		if errors.Is(err, exec.ErrNotFound) {
			http.Error(w, "Fontconfig tool is not available", http.StatusServiceUnavailable)
		} else {
			http.Error(w, "Failed to query fonts", http.StatusInternalServerError)
		}
		return
	}
	if stdout.truncated {
		http.Error(w, "Font query output exceeded the size limit", http.StatusInternalServerError)
		return
	}
	fonts, err := parseFonts(stdout.data)
	if err != nil {
		log.Printf("Invalid %s output: %v", tool, err)
		http.Error(w, "Failed to parse font query output", http.StatusInternalServerError)
		return
	}

	var response any
	if tool == "fc-match" {
		if len(fonts) != 1 {
			http.Error(w, "No unique font match found", http.StatusInternalServerError)
			return
		}
		response = struct {
			Requested string   `json:"requested"`
			Matched   fontInfo `json:"matched"`
		}{Requested: name, Matched: fonts[0]}
	} else {
		response = struct {
			Count int        `json:"count"`
			Fonts []fontInfo `json:"fonts"`
		}{Count: len(fonts), Fonts: fonts}
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(response); err != nil {
		log.Printf("Failed to write font query response: %v", err)
	}
}

func escapeFontFamily(name string) string {
	// These are Fontconfig pattern metacharacters, not shell characters.
	return strings.NewReplacer(`\`, `\\`, `-`, `\-`, `:`, `\:`, `,`, `\,`).Replace(name)
}

func parseFonts(data []byte) ([]fontInfo, error) {
	fonts := make([]fontInfo, 0)
	seen := make(map[fontInfo]bool)
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 2)
		if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" {
			return nil, fmt.Errorf("expected family and style columns")
		}
		font := fontInfo{Family: strings.TrimSpace(parts[0]), Style: strings.TrimSpace(parts[1])}
		if !seen[font] {
			seen[font] = true
			fonts = append(fonts, font)
		}
	}
	sort.Slice(fonts, func(i, j int) bool {
		if fonts[i].Family != fonts[j].Family {
			return fonts[i].Family < fonts[j].Family
		}
		return fonts[i].Style < fonts[j].Style
	})
	return fonts, nil
}
