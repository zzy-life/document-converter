package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func defaultTestConfig(t *testing.T) config {
	t.Helper()
	t.Setenv("MAX_CONCURRENT_CONVERSIONS", "")
	t.Setenv("CONVERSION_TIMEOUT", "")
	t.Setenv("MAX_UPLOAD_SIZE_MB", "")
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestLoadConfig(t *testing.T) {
	cfg := defaultTestConfig(t)
	if cfg.maxConcurrent != 1 || cfg.conversionTimeout != 120*time.Second || cfg.maxUploadSize != 50<<20 {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	t.Setenv("MAX_CONCURRENT_CONVERSIONS", "2")
	t.Setenv("CONVERSION_TIMEOUT", "3m")
	t.Setenv("MAX_UPLOAD_SIZE_MB", "100")
	cfg, err := loadConfig()
	if err != nil || cfg.maxConcurrent != 2 || cfg.conversionTimeout != 3*time.Minute || cfg.maxUploadSize != 100<<20 {
		t.Fatalf("unexpected configured values: %+v, %v", cfg, err)
	}
}

func TestInvalidConfig(t *testing.T) {
	for _, name := range []string{"MAX_CONCURRENT_CONVERSIONS", "CONVERSION_TIMEOUT", "MAX_UPLOAD_SIZE_MB"} {
		for _, value := range []string{"0", "-1", "invalid", "99999999999999999999999999999999"} {
			t.Run(name+"/"+value, func(t *testing.T) {
				defaultTestConfig(t)
				t.Setenv(name, value)
				if _, err := loadConfig(); err == nil {
					t.Fatal("expected invalid configuration to fail")
				}
			})
		}
	}
}

func TestPDFFilter(t *testing.T) {
	for _, tc := range []struct {
		ext    string
		filter string
	}{
		{".doc", "writer_pdf_Export"}, {".docx", "writer_pdf_Export"},
		{".odt", "writer_pdf_Export"}, {".rtf", "writer_pdf_Export"}, {".md", "writer_pdf_Export"},
		{".xls", "calc_pdf_Export"}, {".xlsx", "calc_pdf_Export"},
		{".ods", "calc_pdf_Export"}, {".csv", "calc_pdf_Export"},
		{".ppt", "impress_pdf_Export"}, {".pptx", "impress_pdf_Export"}, {".odp", "impress_pdf_Export"},
	} {
		filter, ok := pdfFilter(tc.ext)
		if !ok || filter != tc.filter {
			t.Errorf("%s: got %q, %t", tc.ext, filter, ok)
		}
	}
	for _, ext := range []string{".html", ".htm", ".exe", ""} {
		if _, ok := pdfFilter(ext); ok {
			t.Errorf("unexpected supported extension %q", ext)
		}
	}
}

func uploadRequest(t *testing.T, filename, content string) *http.Request {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/convert/to-pdf", &body)
	r.Header.Set("Content-Type", writer.FormDataContentType())
	return r
}

func assertTempEmpty(t *testing.T, root string) {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("task directories were not cleaned: %v", entries)
	}
}

func TestConversionValidation(t *testing.T) {
	for _, tc := range []struct {
		name       string
		method     string
		filename   string
		outputExt  string
		limit      int64
		busy       bool
		chunked    bool
		wantStatus int
	}{
		{name: "method", method: http.MethodGet, outputExt: ".pdf", wantStatus: 405},
		{name: "html-pdf", filename: "a.html", outputExt: ".pdf", wantStatus: 400},
		{name: "html-docx", filename: "a.html", outputExt: ".docx", wantStatus: 400},
		{name: "htm-docx", filename: "a.htm", outputExt: ".docx", wantStatus: 400},
		{name: "markdown-docx", filename: "a.md", outputExt: ".docx", wantStatus: 400},
		{name: "markdown-uppercase-docx", filename: "a.MD", outputExt: ".docx", wantStatus: 400},
		{name: "busy", filename: "a.doc", outputExt: ".pdf", busy: true, wantStatus: 503},
		{name: "oversized", filename: "a.doc", outputExt: ".pdf", limit: 32, wantStatus: 413},
		{name: "oversized-chunked", filename: "a.doc", outputExt: ".pdf", limit: 32, chunked: true, wantStatus: 413},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newConversionServer(defaultTestConfig(t), t.TempDir())
			if tc.limit != 0 {
				s.config.maxUploadSize = tc.limit
			}
			if tc.busy {
				s.conversionSlots <- struct{}{}
				defer func() { <-s.conversionSlots }()
			}
			s.commandContext = func(context.Context, string, ...string) *exec.Cmd {
				t.Fatal("command must not run for rejected requests")
				return nil
			}
			r := uploadRequest(t, tc.filename, strings.Repeat("x", 64))
			if tc.method != "" {
				r.Method = tc.method
			}
			if tc.chunked {
				r.ContentLength = -1
			}
			w := httptest.NewRecorder()
			s.handleConversion(w, r, tc.outputExt)
			if w.Code != tc.wantStatus {
				t.Fatalf("got %d: %s", w.Code, w.Body.String())
			}
			if (tc.busy || tc.limit > 0) && w.Header().Get("Connection") != "close" {
				t.Fatal("early upload rejection must close the HTTP/1.x connection")
			}
			if !tc.busy && len(s.conversionSlots) != 0 {
				t.Fatal("conversion slot was not released")
			}
			assertTempEmpty(t, s.tempDir)
		})
	}
}

type readCountingBody struct {
	reads int
}

func (b *readCountingBody) Read([]byte) (int, error) {
	b.reads++
	return 0, io.EOF
}
func (b *readCountingBody) Close() error { return nil }

func TestRejectUnsupportedMediaBeforeReading(t *testing.T) {
	for _, mediaType := range []string{"application/x-www-form-urlencoded", "application/json", ""} {
		t.Run(mediaType, func(t *testing.T) {
			s := newConversionServer(defaultTestConfig(t), t.TempDir())
			body := &readCountingBody{}
			r := httptest.NewRequest(http.MethodPost, "/convert/to-pdf", body)
			r.Header.Set("Content-Type", mediaType)
			w := httptest.NewRecorder()
			s.handleConvert(w, r)
			if w.Code != http.StatusBadRequest || body.reads != 0 {
				t.Fatalf("unsupported media parsed its body: status=%d, reads=%d", w.Code, body.reads)
			}
			if w.Header().Get("Connection") != "close" || len(s.conversionSlots) != 0 {
				t.Fatal("rejected upload must close its connection without reserving capacity")
			}
		})
	}
}

type timeoutBody struct{}

func (timeoutBody) Read([]byte) (int, error) { return 0, os.ErrDeadlineExceeded }
func (timeoutBody) Close() error            { return nil }

func TestUploadTimeoutHasExplicitStatus(t *testing.T) {
	s := newConversionServer(defaultTestConfig(t), t.TempDir())
	r := httptest.NewRequest(http.MethodPost, "/convert/to-pdf", timeoutBody{})
	r.Header.Set("Content-Type", "multipart/form-data; boundary=test")
	ctx, cancel := context.WithCancel(r.Context())
	cancel()
	r = r.WithContext(ctx)
	w := httptest.NewRecorder()
	s.handleConvert(w, r)
	if w.Code != http.StatusRequestTimeout {
		t.Fatalf("expected 408 even when the read timeout cancels context: %d", w.Code)
	}
	if len(s.conversionSlots) != 0 {
		t.Fatal("upload timeout did not release capacity")
	}
}

func TestUploadLimitIncludesTrailingBody(t *testing.T) {
	s := newConversionServer(defaultTestConfig(t), t.TempDir())
	s.config.maxUploadSize = 4096
	r := uploadRequest(t, "input.doc", "document")
	body, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatal(err)
	}
	body = append(body, bytes.Repeat([]byte("x"), 16<<10)...)
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = -1
	s.commandContext = func(context.Context, string, ...string) *exec.Cmd {
		t.Fatal("oversized trailing body must be rejected before conversion")
		return nil
	}
	w := httptest.NewRecorder()
	s.handleConvert(w, r)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("got %d: %s", w.Code, w.Body.String())
	}
	assertTempEmpty(t, s.tempDir)
}

func TestConversionResultsAndCleanup(t *testing.T) {
	for _, tc := range []struct {
		name       string
		filename   string
		outputExt  string
		command    string
		wantStatus int
	}{
		{"pdf", "input.DOCX", ".pdf", "soffice", 200},
		{"docx", "input.doc", ".docx", "soffice", 200},
		{"failed", "input.doc", ".pdf", "fail", 500},
		{"missing-output", "input.doc", ".pdf", "no-output", 500},
		{"timeout", "input.doc", ".pdf", "wait", 504},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newConversionServer(defaultTestConfig(t), t.TempDir())
			if tc.command == "wait" {
				s.config.conversionTimeout = 100 * time.Millisecond
			}
			var profile string
			s.commandContext = func(ctx context.Context, name string, args ...string) *exec.Cmd {
				if name != "soffice" {
					t.Fatalf("unexpected command %s", name)
				}
				profile = args[0]
				return helperCommand(ctx, tc.command, args...)
			}
			w := httptest.NewRecorder()
			s.handleConversion(w, uploadRequest(t, tc.filename, "document"), tc.outputExt)
			if w.Code != tc.wantStatus {
				t.Fatalf("got %d: %s", w.Code, w.Body.String())
			}
			if tc.wantStatus == 200 {
				if w.Body.String() != "converted-document" {
					t.Fatalf("unexpected body %q", w.Body.String())
				}
				if !strings.Contains(w.Header().Get("Content-Disposition"), "output"+tc.outputExt) {
					t.Fatal("missing download filename")
				}
			}
			if !strings.HasPrefix(profile, "-env:UserInstallation=file:///") {
				t.Fatalf("unexpected profile argument %q", profile)
			}
			if len(s.conversionSlots) != 0 || len(s.activeDirs) != 0 {
				t.Fatal("conversion state was not released")
			}
			assertTempEmpty(t, s.tempDir)
		})
	}
}

func TestMarkdownToPDF(t *testing.T) {
	const markdown = "# 中文标题\n\nHello **Markdown**.\n\n- 第一项\n"
	for _, filename := range []string{"input.md", "input.MD"} {
		t.Run(filename, func(t *testing.T) {
			s := newConversionServer(defaultTestConfig(t), t.TempDir())
			// Check upload preservation and command arguments, not Markdown rendering.
			s.commandContext = func(ctx context.Context, name string, args ...string) *exec.Cmd {
				if name != "soffice" || len(args) != 7 {
					t.Fatalf("unexpected command: %s %q", name, args)
				}
				workDir := filepath.Dir(args[4])
				wantArgs := []string{
					"-env:UserInstallation=" + fileURI(filepath.Join(workDir, "profile")),
					"--headless", "--convert-to", "pdf:writer_pdf_Export",
					filepath.Join(workDir, "input.md"), "--outdir", workDir,
				}
				if !reflect.DeepEqual(args, wantArgs) {
					t.Fatalf("unexpected Markdown conversion arguments: %q", args)
				}
				data, err := os.ReadFile(args[4])
				if err != nil {
					t.Fatal(err)
				}
				if string(data) != markdown {
					t.Fatalf("uploaded Markdown changed: %q", data)
				}
				return helperCommand(ctx, name, args...)
			}
			w := httptest.NewRecorder()
			s.handleConvert(w, uploadRequest(t, filename, markdown))
			if w.Code != http.StatusOK || w.Body.String() != "converted-document" {
				t.Fatalf("unexpected conversion response: %d, %q", w.Code, w.Body.String())
			}
			if w.Header().Get("Content-Type") != "application/pdf" {
				t.Fatalf("unexpected content type: %q", w.Header().Get("Content-Type"))
			}
			if w.Header().Get("Content-Disposition") != `attachment; filename="output.pdf"` {
				t.Fatalf("unexpected download header: %q", w.Header().Get("Content-Disposition"))
			}
			if len(s.conversionSlots) != 0 || len(s.activeDirs) != 0 {
				t.Fatal("conversion state was not released")
			}
			assertTempEmpty(t, s.tempDir)
		})
	}
}

func TestConversionCancellation(t *testing.T) {
	s := newConversionServer(defaultTestConfig(t), t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	readyFile := filepath.Join(t.TempDir(), "started")
	s.commandContext = func(commandCtx context.Context, _ string, _ ...string) *exec.Cmd {
		return helperCommand(commandCtx, "wait-ready", readyFile)
	}
	w := httptest.NewRecorder()
	r := uploadRequest(t, "input.doc", "document").WithContext(ctx)
	done := make(chan struct{})
	go func() {
		s.handleConvert(w, r)
		close(done)
	}()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
waitForStart:
	for {
		select {
		case <-ticker.C:
			if _, err := os.Stat(readyFile); err == nil {
				break waitForStart
			}
		case <-done:
			t.Fatal("conversion ended before the child process started")
		case <-deadline.C:
			cancel()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("canceled conversion did not exit")
			}
			t.Fatal("child process did not start")
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("running conversion did not stop on cancellation")
	}
	assertTempEmpty(t, s.tempDir)
	if len(s.conversionSlots) != 0 || w.Body.Len() != 0 {
		t.Fatal("canceled request must release its slot without writing a document")
	}
}

func TestTaskIsolationAndSweeper(t *testing.T) {
	s := newConversionServer(defaultTestConfig(t), t.TempDir())
	first, err := s.createWorkDir()
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.createWorkDir()
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("requests share a task directory")
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(first, old, old); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(s.tempDir, "convert-abandoned")
	if err := os.Mkdir(stale, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(s.tempDir, "20260327120000.doc")
	if err := os.WriteFile(legacy, []byte("old upload"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(legacy, old, old); err != nil {
		t.Fatal(err)
	}
	s.cleanupExpiredFiles(time.Now(), time.Hour)
	if _, err := os.Stat(first); err != nil {
		t.Fatal("active task was deleted: ", err)
	}
	if _, err := os.Stat(second); err != nil {
		t.Fatal("second active task was deleted: ", err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatal("stale task was not deleted: ", err)
	}
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Fatal("legacy temporary file was not deleted: ", err)
	}
	s.removeWorkDir(first)
	s.removeWorkDir(second)
	assertTempEmpty(t, s.tempDir)
}

func TestLimitedBuffer(t *testing.T) {
	buffer := &limitedBuffer{limit: 4}
	if n, err := buffer.Write([]byte("abc")); n != 3 || err != nil {
		t.Fatalf("unexpected write: %d, %v", n, err)
	}
	if n, err := buffer.Write([]byte("def")); n != 3 || err != nil {
		t.Fatalf("unexpected write: %d, %v", n, err)
	}
	buffer.Write([]byte("more"))
	if string(buffer.data) != "abcd" || !buffer.truncated {
		t.Fatalf("unexpected bounded data: %q, %t", buffer.data, buffer.truncated)
	}
}

func TestMultipartSpillCleanup(t *testing.T) {
	s := newConversionServer(defaultTestConfig(t), t.TempDir())
	r := uploadRequest(t, "input.doc", strings.Repeat("x", multipartMemory+1024))
	var multipartPath string
	s.commandContext = func(ctx context.Context, _ string, args ...string) *exec.Cmd {
		file, err := r.MultipartForm.File["file"][0].Open()
		if err != nil {
			t.Fatal(err)
		}
		if diskFile, ok := file.(*os.File); ok {
			multipartPath = diskFile.Name()
		}
		file.Close()
		return helperCommand(ctx, "soffice", args...)
	}
	w := httptest.NewRecorder()
	s.handleConvert(w, r)
	if w.Code != http.StatusOK || multipartPath == "" {
		t.Fatalf("expected successful conversion with multipart spill: %d, %q", w.Code, multipartPath)
	}
	if _, err := os.Stat(multipartPath); !os.IsNotExist(err) {
		t.Fatalf("multipart file was not removed: %v", err)
	}
	assertTempEmpty(t, s.tempDir)
}

type failingResponseWriter struct {
	header http.Header
}

func (w *failingResponseWriter) Header() http.Header { return w.header }
func (w *failingResponseWriter) WriteHeader(int)     {}
func (w *failingResponseWriter) Write([]byte) (int, error) {
	return 0, errors.New("client disconnected")
}

func TestConversionSlotHeldDuringResponse(t *testing.T) {
	s := newConversionServer(defaultTestConfig(t), t.TempDir())
	s.commandContext = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		return helperCommand(ctx, name, args...)
	}
	w := &checkingResponseWriter{
		header: make(http.Header),
		check: func() {
			if len(s.conversionSlots) != 1 {
				t.Fatal("conversion capacity was released before response completion")
			}
			if len(s.activeDirs) != 1 {
				t.Fatal("task directory was removed before response completion")
			}
		},
	}
	s.handleConvert(w, uploadRequest(t, "input.doc", "document"))
	assertTempEmpty(t, s.tempDir)
}

type checkingResponseWriter struct {
	header http.Header
	check  func()
}

func (w *checkingResponseWriter) Header() http.Header { return w.header }
func (w *checkingResponseWriter) WriteHeader(int)     {}
func (w *checkingResponseWriter) Write(p []byte) (int, error) {
	w.check()
	return len(p), nil
}

func TestDownloadFailureCleanup(t *testing.T) {
	s := newConversionServer(defaultTestConfig(t), t.TempDir())
	s.commandContext = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		return helperCommand(ctx, name, args...)
	}
	w := &failingResponseWriter{header: make(http.Header)}
	s.handleConvert(w, uploadRequest(t, "input.doc", "document"))
	assertTempEmpty(t, s.tempDir)
	if len(s.conversionSlots) != 0 {
		t.Fatal("download failure did not release conversion capacity")
	}
}

func TestFileURI(t *testing.T) {
	if got := fileURI("/tmp/font task/#profile"); got != "file:///tmp/font%20task/%23profile" {
		t.Fatalf("unexpected URI %q", got)
	}
	if got := fileURI("C:/font task/profile"); got != "file:///C:/font%20task/profile" {
		t.Fatalf("unexpected Windows URI %q", got)
	}
}

func TestFontParsingAndEscaping(t *testing.T) {
	fonts, err := parseFonts([]byte("Z Font\tRegular\nA Font\tBold\nA Font\tBold\n"))
	want := []fontInfo{{Family: "A Font", Style: "Bold"}, {Family: "Z Font", Style: "Regular"}}
	if err != nil || !reflect.DeepEqual(fonts, want) {
		t.Fatalf("unexpected fonts: %+v, %v", fonts, err)
	}
	if _, err := parseFonts([]byte("invalid")); err == nil {
		t.Fatal("malformed output must fail")
	}
	empty, err := parseFonts(nil)
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatal("empty font lists must encode as an empty array")
	}
	if got := escapeFontFamily(`a-b:c,d\e`); got != `a\-b\:c\,d\\e` {
		t.Fatalf("unexpected escaped pattern %q", got)
	}
}

func TestFontToolUnavailable(t *testing.T) {
	s := newConversionServer(defaultTestConfig(t), t.TempDir())
	s.commandContext = func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, "document-converter-test-missing-font-tool")
		cmd.Err = exec.ErrNotFound
		return cmd
	}
	w := httptest.NewRecorder()
	s.handleFonts(w, httptest.NewRequest(http.MethodGet, "/fonts", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("missing Fontconfig tool should return 503: %d", w.Code)
	}
	if len(s.fontSlots) != 0 {
		t.Fatal("failed font command did not release capacity")
	}
}

func TestFontMethods(t *testing.T) {
	s := newConversionServer(defaultTestConfig(t), t.TempDir())
	s.commandContext = func(context.Context, string, ...string) *exec.Cmd {
		t.Fatal("invalid methods must not start a font command")
		return nil
	}
	for _, tool := range []string{"fc-list", "fc-match"} {
		w := httptest.NewRecorder()
		s.handleFontQuery(w, httptest.NewRequest(http.MethodPost, "/fonts", nil), tool)
		if w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != http.MethodGet {
			t.Fatalf("unexpected method response: %d, %v", w.Code, w.Header())
		}
	}
}

func TestFontInputValidation(t *testing.T) {
	for _, name := range []string{"", " ", "Font\nName", "Font\x00Name", "Font\tName", "\nFont", "Font\r", "\tFont", "Font\t", "Font\xffName", strings.Repeat("x", 257)} {
		t.Run(fmt.Sprintf("%q", name), func(t *testing.T) {
			s := newConversionServer(defaultTestConfig(t), t.TempDir())
			s.commandContext = func(context.Context, string, ...string) *exec.Cmd {
				t.Fatal("invalid font names must not reach Fontconfig")
				return nil
			}
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodGet, "/fonts/match?name="+url.QueryEscape(name), nil)
			s.handleFontMatch(w, r)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("got %d: %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestFontQueries(t *testing.T) {
	for _, tc := range []struct {
		name       string
		tool       string
		url        string
		command    string
		busy       bool
		wantStatus int
	}{
		{"list", "fc-list", "/fonts", "fc-list", false, 200},
		{"match", "fc-match", "/fonts/match?name=Missing%20Font", "fc-match", false, 200},
		{"missing-name", "fc-match", "/fonts/match", "", false, 400},
		{"busy", "fc-list", "/fonts", "", true, 503},
		{"failed", "fc-list", "/fonts", "fail", false, 500},
		{"truncated", "fc-list", "/fonts", "large-output", false, 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newConversionServer(defaultTestConfig(t), t.TempDir())
			s.commandContext = func(ctx context.Context, _ string, args ...string) *exec.Cmd {
				if tc.command == "" {
					t.Fatal("command must not run")
				}
				return helperCommand(ctx, tc.command, args...)
			}
			if tc.busy {
				s.fontSlots <- struct{}{}
				defer func() { <-s.fontSlots }()
			}
			w := httptest.NewRecorder()
			s.handleFontQuery(w, httptest.NewRequest(http.MethodGet, tc.url, nil), tc.tool)
			if w.Code != tc.wantStatus {
				t.Fatalf("got %d: %s", w.Code, w.Body.String())
			}
			if tc.wantStatus == 200 {
				if !json.Valid(w.Body.Bytes()) {
					t.Fatal("font response is not JSON")
				}
				if tc.tool == "fc-match" && !strings.Contains(w.Body.String(), `"family":"Fallback Font"`) {
					t.Fatalf("missing actual fallback: %s", w.Body.String())
				}
			}
			if len(s.conversionSlots) != 0 {
				t.Fatal("font query used conversion capacity")
			}
			if !tc.busy && len(s.fontSlots) != 0 {
				t.Fatal("font query did not release its capacity")
			}
		})
	}
}

// Reuse the test executable as an external command; tests do not need LibreOffice.
func helperCommand(ctx context.Context, name string, args ...string) *exec.Cmd {
	helperArgs := []string{"-test.run=^TestCommandHelper$", "--", name}
	helperArgs = append(helperArgs, args...)
	cmd := exec.CommandContext(ctx, os.Args[0], helperArgs...)
	cmd.Env = append(os.Environ(), "DOCUMENT_CONVERTER_TEST_HELPER=1")
	return cmd
}

func TestCommandHelper(t *testing.T) {
	if os.Getenv("DOCUMENT_CONVERTER_TEST_HELPER") != "1" {
		return
	}
	var args []string
	for i, arg := range os.Args {
		if arg == "--" {
			args = os.Args[i+1:]
			break
		}
	}
	if len(args) == 0 {
		os.Exit(2)
	}
	switch args[0] {
	case "soffice":
		outDir := ""
		ext := ""
		for i, arg := range args {
			if arg == "--outdir" && i+1 < len(args) {
				outDir = args[i+1]
			}
			if arg == "--convert-to" && i+1 < len(args) {
				ext = strings.SplitN(args[i+1], ":", 2)[0]
			}
		}
		if outDir == "" || ext == "" {
			os.Exit(2)
		}
		if err := os.WriteFile(filepath.Join(outDir, "input."+ext), []byte("converted-document"), 0600); err != nil {
			os.Exit(2)
		}
	case "fc-list":
		fmt.Print("Z Font\tRegular\nA Font\tBold\nA Font\tBold\n")
	case "fc-match":
		fmt.Print("Fallback Font\tRegular\n")
	case "fail":
		fmt.Fprintln(os.Stderr, "simulated command failure")
		os.Exit(1)
	case "wait":
		time.Sleep(30 * time.Second)
	case "wait-ready":
		if len(args) != 2 {
			os.Exit(2)
		}
		if err := os.WriteFile(args[1], []byte("started"), 0600); err != nil {
			os.Exit(2)
		}
		time.Sleep(30 * time.Second)
	case "no-output":
	case "large-output":
		chunk := strings.Repeat("x", 64<<10)
		for i := 0; i < 80; i++ {
			fmt.Print(chunk)
		}
	default:
		os.Exit(2)
	}
	os.Exit(0)
}
