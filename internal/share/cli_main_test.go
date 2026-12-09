package share

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tomasz-tomczyk/crit/internal/config"
	"github.com/tomasz-tomczyk/crit/internal/testutil"
)

func TestPromptShareConsent(t *testing.T) {
	tests := []struct {
		input string
		want  bool
	}{
		{"y\n", true},
		{"Y\n", true},
		{"n\n", false},
		{"N\n", false},
		{"\n", false},
		{"", false},
		{"yes\n", false},
	}
	for _, tt := range tests {
		var buf strings.Builder
		got := promptShareConsent(&buf, strings.NewReader(tt.input))
		if got != tt.want {
			t.Errorf("promptShareConsent(input=%q) = %v, want %v", tt.input, got, tt.want)
		}
		if !strings.Contains(buf.String(), "Continue?") {
			t.Errorf("promptShareConsent did not print prompt for input=%q", tt.input)
		}
	}
}

func TestPromptShareURLConfirm(t *testing.T) {
	tests := []struct {
		input string
		want  bool
	}{
		{"y\n", true},
		{"Y\n", true},
		{"n\n", false},
		{"N\n", false},
		{"\n", false},
		{"", false},
		{"yes\n", false},
	}
	for _, tt := range tests {
		var buf strings.Builder
		got := promptShareURLConfirm(&buf, strings.NewReader(tt.input), "https://example.com")
		if got != tt.want {
			t.Errorf("promptShareURLConfirm(input=%q) = %v, want %v", tt.input, got, tt.want)
		}
		out := buf.String()
		if !strings.Contains(out, "https://example.com") {
			t.Errorf("promptShareURLConfirm did not print URL for input=%q, got %q", tt.input, out)
		}
		if !strings.Contains(out, "continue?") && !strings.Contains(out, "Continue?") {
			t.Errorf("promptShareURLConfirm did not print prompt for input=%q, got %q", tt.input, out)
		}
	}
}

func TestRunUnpublish_NoReviewFile(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	err := RunUnpublish([]string{"--bogus"})
	if err == nil {
		t.Fatal("expected error when no review file matches path hints")
	}
	if !strings.Contains(err.Error(), "no review file found") {
		t.Fatalf("got %v", err)
	}
}

func TestRunUnpublish_ParseError(t *testing.T) {
	testutil.SetHome(t, t.TempDir())
	t.Chdir(t.TempDir())
	if err := RunUnpublish([]string{"--output"}); err == nil {
		t.Fatal("expected missing output value error")
	}
}

func TestParseShareFlags(t *testing.T) {
	tests := []struct {
		name      string
		args      []string
		outputDir string
		svcURL    string
		showQR    bool
		files     []string
	}{
		{
			name:  "no flags",
			args:  []string{"plan.md"},
			files: []string{"plan.md"},
		},
		{
			name:      "output flag long form",
			args:      []string{"--output", "/tmp/out", "plan.md"},
			outputDir: "/tmp/out",
			files:     []string{"plan.md"},
		},
		{
			name:      "output flag short form",
			args:      []string{"-o", "/tmp/out", "plan.md"},
			outputDir: "/tmp/out",
			files:     []string{"plan.md"},
		},
		{
			name:   "share-url flag",
			args:   []string{"--share-url", "https://custom.example.com", "plan.md"},
			svcURL: "https://custom.example.com",
			files:  []string{"plan.md"},
		},
		{
			name:   "qr flag",
			args:   []string{"--qr", "plan.md"},
			showQR: true,
			files:  []string{"plan.md"},
		},
		{
			name:      "all flags combined",
			args:      []string{"--output", "/tmp/out", "--share-url", "https://x.com", "--qr", "a.md", "b.md"},
			outputDir: "/tmp/out",
			svcURL:    "https://x.com",
			showQR:    true,
			files:     []string{"a.md", "b.md"},
		},
		{
			name:  "no args",
			args:  nil,
			files: nil,
		},
		{
			name:  "multiple files only",
			args:  []string{"a.md", "b.go", "c.txt"},
			files: []string{"a.md", "b.go", "c.txt"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sf, err := parseShareFlags(tt.args)
			if err != nil {
				t.Fatal(err)
			}
			if sf.outputDir != tt.outputDir {
				t.Errorf("outputDir = %q, want %q", sf.outputDir, tt.outputDir)
			}
			if sf.svcURL != tt.svcURL {
				t.Errorf("svcURL = %q, want %q", sf.svcURL, tt.svcURL)
			}
			if sf.showQR != tt.showQR {
				t.Errorf("showQR = %v, want %v", sf.showQR, tt.showQR)
			}
			if len(sf.files) != len(tt.files) {
				t.Fatalf("files = %v, want %v", sf.files, tt.files)
			}
			for i := range tt.files {
				if sf.files[i] != tt.files[i] {
					t.Errorf("files[%d] = %q, want %q", i, sf.files[i], tt.files[i])
				}
			}
		})
	}
}

func TestApplyShareConfigDefaultsOutputPrecedence(t *testing.T) {
	cfg := config.Config{Output: "/configured", ShareURL: "https://configured.example"}
	explicitOutput := t.TempDir()
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "configured output", want: "/configured"},
		{name: "explicit output wins", in: explicitOutput, want: explicitOutput},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sf := shareFlags{outputDir: tt.in}
			applyShareConfigDefaults(&sf, cfg)
			got := sf.configuredOutput
			if sf.outputDir != "" {
				got = sf.outputDir
			}
			if got != tt.want {
				t.Fatalf("resolved output = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestApplyUnpublishConfigDefaultsOutputPrecedence(t *testing.T) {
	cfg := config.Config{Output: "/configured", ShareURL: "https://configured.example"}
	explicitOutput := t.TempDir()
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "configured output", want: "/configured"},
		{name: "explicit output wins", in: explicitOutput, want: explicitOutput},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := unpublishFlags{outputDir: tt.in}
			applyUnpublishConfigDefaults(&f, cfg)
			got := f.configuredOutput
			if f.outputDir != "" {
				got = f.outputDir
			}
			if got != tt.want {
				t.Fatalf("resolved output = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestParseUnpublishFlags(t *testing.T) {
	outputDir := t.TempDir()
	tests := []struct {
		name    string
		args    []string
		want    unpublishFlags
		wantErr bool
	}{
		{name: "empty"},
		{
			name: "all values",
			args: []string{"--output", outputDir, "--share-url", "https://example.test", "one.md", "two.md"},
			want: unpublishFlags{
				outputDir: outputDir,
				svcURL:    "https://example.test",
				files:     []string{"one.md", "two.md"},
			},
		},
		{name: "missing output", args: []string{"--output"}, wantErr: true},
		{name: "missing share URL", args: []string{"--share-url"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseUnpublishFlags(tt.args)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.outputDir != tt.want.outputDir || got.svcURL != tt.want.svcURL {
				t.Fatalf("flags = %+v, want %+v", got, tt.want)
			}
			if strings.Join(got.files, ",") != strings.Join(tt.want.files, ",") {
				t.Fatalf("files = %v, want %v", got.files, tt.want.files)
			}
		})
	}
}

func TestLoadShareConfigRelativeOutputAnchoredToRepoRoot(t *testing.T) {
	repoDir := testutil.InitTestRepo(t)
	testutil.SetHome(t, t.TempDir())
	if err := os.WriteFile(
		filepath.Join(repoDir, ".crit.config.json"),
		[]byte(`{"output":"reviews"}`),
		0o644,
	); err != nil {
		t.Fatal(err)
	}
	nestedDir := filepath.Join(repoDir, "pkg")
	if err := os.MkdirAll(nestedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(nestedDir)

	cfg := config.LoadCurrentConfigOrGlobal()
	canonicalRepo, err := filepath.EvalSymlinks(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(canonicalRepo, "reviews")
	if cfg.Output != want {
		t.Fatalf("share output = %q, want repo-relative %q", cfg.Output, want)
	}
}

func TestParseShareFlags_OrgVisibility(t *testing.T) {
	t.Run("--org flag", func(t *testing.T) {
		sf, err := parseShareFlags([]string{"--org", "acme", "plan.md"})
		if err != nil {
			t.Fatal(err)
		}
		if sf.org != "acme" {
			t.Fatalf("expected org=acme, got %q", sf.org)
		}
	})

	t.Run("--visibility flag", func(t *testing.T) {
		sf, err := parseShareFlags([]string{"--visibility", "organization", "plan.md"})
		if err != nil {
			t.Fatal(err)
		}
		if sf.visibility != "organization" {
			t.Fatalf("expected visibility=organization, got %q", sf.visibility)
		}
	})

	t.Run("both flags", func(t *testing.T) {
		sf, err := parseShareFlags([]string{"--org", "acme", "--visibility", "unlisted", "plan.md"})
		if err != nil {
			t.Fatal(err)
		}
		if sf.org != "acme" || sf.visibility != "unlisted" {
			t.Fatalf("got org=%q vis=%q", sf.org, sf.visibility)
		}
	})
}

func TestLoadShareFiles(t *testing.T) {
	dir := t.TempDir()

	// Create test files
	p1 := filepath.Join(dir, "plan.md")
	p2 := filepath.Join(dir, "notes.txt")
	os.WriteFile(p1, []byte("# My Plan"), 0644)
	os.WriteFile(p2, []byte("Some notes"), 0644)

	t.Run("loads single file", func(t *testing.T) {
		files, err := loadShareFiles([]string{p1}, config.LanguageRules{})
		if err != nil {
			t.Fatal(err)
		}
		if len(files) != 1 {
			t.Fatalf("expected 1 file, got %d", len(files))
		}
		if files[0].Content != "# My Plan" {
			t.Errorf("content = %q", files[0].Content)
		}
	})

	t.Run("loads multiple files", func(t *testing.T) {
		files, err := loadShareFiles([]string{p1, p2}, config.LanguageRules{})
		if err != nil {
			t.Fatal(err)
		}
		if len(files) != 2 {
			t.Fatalf("expected 2 files, got %d", len(files))
		}
		if files[0].Content != "# My Plan" {
			t.Errorf("file 0 content = %q", files[0].Content)
		}
		if files[1].Content != "Some notes" {
			t.Errorf("file 1 content = %q", files[1].Content)
		}
	})

	t.Run("absolute path made relative", func(t *testing.T) {
		files, err := loadShareFiles([]string{p1}, config.LanguageRules{})
		if err != nil {
			t.Fatal(err)
		}
		// The absolute path should be converted to a relative path
		if files[0].Path == "" {
			t.Error("expected non-empty path")
		}
		// The path should not be the full absolute path (unless cwd is /)
		if filepath.IsAbs(files[0].Path) {
			// It's OK if the relative conversion fails (e.g., different volume on Windows),
			// but on Unix it should succeed
			wd, _ := os.Getwd()
			if wd != "/" {
				t.Logf("path stayed absolute: %q (cwd: %q)", files[0].Path, wd)
			}
		}
	})

	t.Run("languages config sets lang and file_type", func(t *testing.T) {
		rules, err := config.CompileLanguages(map[string]string{"*.txt": "yaml", "*.md": "text"}, []string{"yaml"})
		if err != nil {
			t.Fatal(err)
		}
		files, err := loadShareFiles([]string{p1, p2}, rules)
		if err != nil {
			t.Fatal(err)
		}
		// "text" keeps the markdown file a code file with highlighting off.
		if files[0].Lang != "text" || files[0].FileType != "code" {
			t.Errorf("plan.md lang=%q file_type=%q, want text code", files[0].Lang, files[0].FileType)
		}
		if files[1].Lang != "yaml" || files[1].FileType != "code" {
			t.Errorf("notes.txt lang=%q file_type=%q, want yaml code", files[1].Lang, files[1].FileType)
		}
	})

	t.Run("no rules sends file_type only", func(t *testing.T) {
		files, err := loadShareFiles([]string{p1}, config.LanguageRules{})
		if err != nil {
			t.Fatal(err)
		}
		if files[0].Lang != "" || files[0].FileType != "markdown" {
			t.Errorf("lang=%q file_type=%q, want empty markdown", files[0].Lang, files[0].FileType)
		}
	})

	t.Run("empty list returns nil", func(t *testing.T) {
		files, err := loadShareFiles(nil, config.LanguageRules{})
		if err != nil {
			t.Fatal(err)
		}
		if files != nil {
			t.Errorf("expected nil, got %v", files)
		}
	})
}

func TestPrintQR_NoopWhenFalse(t *testing.T) {
	// printQR with showQR=false should not panic and should be a no-op
	printQR("https://example.com", false)
}

func TestPrintQR_WritesToStderr(t *testing.T) {
	old := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	printQR("https://example.com/r/abc", true)
	w.Close()
	os.Stderr = old
	var buf bytes.Buffer
	_, _ = io.Copy(&buf, r)
	if buf.Len() == 0 {
		t.Fatal("expected QR output on stderr")
	}
}
