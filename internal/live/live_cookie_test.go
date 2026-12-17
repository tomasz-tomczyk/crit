package live

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveLiveCookies_FlagsOnly(t *testing.T) {
	got, err := resolveLiveCookies([]string{"session=abc", "other=def"}, "", Config{}, "")
	if err != nil {
		t.Fatalf("resolveLiveCookies: %v", err)
	}
	want := "session=abc; other=def"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestResolveLiveCookies_ConfigAndFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cookies.txt")
	if err := os.WriteFile(path, []byte("from_file=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{LiveCookie: "from_cfg=1", LiveCookieFile: path}
	got, err := resolveLiveCookies([]string{"from_flag=1"}, "", cfg, dir)
	if err != nil {
		t.Fatalf("resolveLiveCookies: %v", err)
	}
	want := "from_flag=1; from_cfg=1; from_file=1"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestResolveLiveCookies_FlagFileOverridesConfigFile(t *testing.T) {
	dir := t.TempDir()
	flagPath := filepath.Join(dir, "flag.txt")
	cfgPath := filepath.Join(dir, "cfg.txt")
	if err := os.WriteFile(flagPath, []byte("flag_file=1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte("cfg_file=1"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := resolveLiveCookies(nil, flagPath, Config{LiveCookieFile: cfgPath}, dir)
	if err != nil {
		t.Fatalf("resolveLiveCookies: %v", err)
	}
	want := "flag_file=1"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestReadLiveCookieFile_Netscape(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jar.txt")
	content := "# Netscape HTTP Cookie File\n" +
		".example.com\tTRUE\t/\tFALSE\t0\tsession\tabc123\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := readLiveCookieFile(path)
	if err != nil {
		t.Fatalf("readLiveCookieFile: %v", err)
	}
	if got != "session=abc123" {
		t.Fatalf("got %q, want session=abc123", got)
	}
}

// Session cookies are usually HttpOnly, and curl and browser exporters write
// those lines with a "#HttpOnly_" prefix on the domain; they are cookies, not
// comments.
func TestReadLiveCookieFile_NetscapeHttpOnly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jar.txt")
	content := "# Netscape HTTP Cookie File\n" +
		"#HttpOnly_.example.com\tTRUE\t/\tTRUE\t0\tsession\tabc123\n" +
		".example.com\tTRUE\t/\tFALSE\t0\ttheme\tdark\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := readLiveCookieFile(path)
	if err != nil {
		t.Fatalf("readLiveCookieFile: %v", err)
	}
	if got != "session=abc123; theme=dark" {
		t.Fatalf("got %q, want session=abc123; theme=dark", got)
	}
}

func TestReadLiveCookieFile_JarEdgeCases(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    string
	}{
		{"empty value keeps its trailing tab", "#HttpOnly_.example.com\tTRUE\t/\tTRUE\t0\tflag\t\n.example.com\tTRUE\t/\tFALSE\t0\ta\tb\n", "flag=; a=b"},
		{"CRLF line endings", "# Netscape HTTP Cookie File\r\n#HttpOnly_.example.com\tTRUE\t/\tTRUE\t0\tsid\tabc\r\n", "sid=abc"},
		{"HttpOnly prefix on a non-jar line is a comment", "#HttpOnly_ note about this jar\n.example.com\tTRUE\t/\tFALSE\t0\ta\tb\n", "a=b"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "jar.txt")
			if err := os.WriteFile(path, []byte(tt.content), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := readLiveCookieFile(path)
			if err != nil {
				t.Fatalf("readLiveCookieFile: %v", err)
			}
			if got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestResolveLiveCookies_ProjectRelativeCookieFile(t *testing.T) {
	dir := t.TempDir()
	cookiePath := filepath.Join(dir, ".crit", "live-cookies.txt")
	if err := os.MkdirAll(filepath.Dir(cookiePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cookiePath, []byte("session=from_project\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{LiveCookieFile: ".crit/live-cookies.txt"}
	got, err := resolveLiveCookies(nil, "", cfg, dir)
	if err != nil {
		t.Fatalf("resolveLiveCookies: %v", err)
	}
	if got != "session=from_project" {
		t.Fatalf("got %q, want session=from_project", got)
	}
}

func TestResolveCookieFilePath(t *testing.T) {
	t.Run("absolute unchanged", func(t *testing.T) {
		abs := filepath.Join(t.TempDir(), "cookies.txt")
		got := resolveCookieFilePath(abs, filepath.Join(t.TempDir(), "repo"))
		if got != abs {
			t.Fatalf("got %q, want %q", got, abs)
		}
	})
	t.Run("relative joins config dir", func(t *testing.T) {
		got := resolveCookieFilePath(".crit/live-cookies.txt", "/repo")
		want := filepath.Join("/repo", ".crit/live-cookies.txt")
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})
	t.Run("empty config dir leaves relative", func(t *testing.T) {
		got := resolveCookieFilePath("cookies.txt", "")
		if got != "cookies.txt" {
			t.Fatalf("got %q", got)
		}
	})
}

func TestJoinCookieHeader_SkipsEmptyParts(t *testing.T) {
	got := joinCookieHeader([]string{" a=1 ", "", "  ", "b=2"})
	if got != "a=1; b=2" {
		t.Fatalf("got %q", got)
	}
}

func TestReadLiveCookieFile_Missing(t *testing.T) {
	_, err := readLiveCookieFile(filepath.Join(t.TempDir(), "nope.txt"))
	if err == nil {
		t.Fatal("expected error for missing file")
	}
}

func TestReadLiveCookieFile_RawMultiLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cookies.txt")
	if err := os.WriteFile(path, []byte("a=1\nb=2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := readLiveCookieFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != "a=1; b=2" {
		t.Fatalf("got %q", got)
	}
}

func TestParseNetscapeCookieLine_Invalid(t *testing.T) {
	if _, _, ok := parseNetscapeCookieLine("not-a-jar-line"); ok {
		t.Fatal("expected false for non-netscape line")
	}
	if _, _, ok := parseNetscapeCookieLine("a\tb\tc\td\te\t\tvalue"); ok {
		t.Fatal("expected false when cookie name empty")
	}
}

func TestStringSliceFlag_SetAndString(t *testing.T) {
	var f stringSliceFlag
	if err := f.Set("a=1"); err != nil {
		t.Fatal(err)
	}
	if err := f.Set("b=2"); err != nil {
		t.Fatal(err)
	}
	if f.String() != "a=1; b=2" {
		t.Fatalf("String() = %q", f.String())
	}
}

func TestResolveLiveCookies_MissingFile(t *testing.T) {
	_, err := resolveLiveCookies(nil, filepath.Join(t.TempDir(), "missing.txt"), Config{}, t.TempDir())
	if err == nil {
		t.Fatal("expected error")
	}
}

func TestCheckLiveCookiesExposure(t *testing.T) {
	tests := []struct {
		name      string
		host      string
		publicURL string
		flags     liveCLIFlags
		cfg       Config
		wantErr   bool
	}{
		{"no cookies, tailnet host", "100.64.0.6", "", liveCLIFlags{}, Config{}, false},
		{"cookie flag, loopback", "127.0.0.1", "", liveCLIFlags{cookieFlags: stringSliceFlag{"s=1"}}, Config{}, false},
		{"cookie flag, empty host", "", "", liveCLIFlags{cookieFlags: stringSliceFlag{"s=1"}}, Config{}, false},
		{"cookie flag, localhost", "localhost", "", liveCLIFlags{cookieFlags: stringSliceFlag{"s=1"}}, Config{}, false},
		{"cookie flag, tailnet host", "100.64.0.6", "", liveCLIFlags{cookieFlags: stringSliceFlag{"s=1"}}, Config{}, true},
		{"cookie flag, public URL", "127.0.0.1", "http://box.example:4190", liveCLIFlags{cookieFlags: stringSliceFlag{"s=1"}}, Config{}, true},
		{"cookie file, public URL", "127.0.0.1", "http://box.example:4190", liveCLIFlags{cookieFile: "c.txt"}, Config{}, true},
		{"cdp url, public URL", "127.0.0.1", "http://box.example:4190", liveCLIFlags{cdpURL: "http://127.0.0.1:9222"}, Config{}, true},
		{"no cookies, public URL", "127.0.0.1", "http://box.example:4190", liveCLIFlags{}, Config{}, false},
		{"cookie file, all interfaces", "0.0.0.0", "", liveCLIFlags{cookieFile: "c.txt"}, Config{}, true},
		{"cdp url, tailnet host", "100.64.0.6", "", liveCLIFlags{cdpURL: "http://127.0.0.1:9222"}, Config{}, true},
		{"config cookie, tailnet host", "100.64.0.6", "", liveCLIFlags{}, Config{LiveCookie: "s=1"}, true},
		{"config cookie file, tailnet host", "100.64.0.6", "", liveCLIFlags{}, Config{LiveCookieFile: "c.txt"}, true},
		{"config cdp url, tailnet host", "100.64.0.6", "", liveCLIFlags{}, Config{LiveCDPURL: "http://127.0.0.1:9222"}, true},
		{"config cookie, public URL", "127.0.0.1", "http://box.example:4190", liveCLIFlags{}, Config{LiveCookie: "s=1"}, true},
		{"config cookie file, public URL", "127.0.0.1", "http://box.example:4190", liveCLIFlags{}, Config{LiveCookieFile: "c.txt"}, true},
		{"config cdp url, public URL", "127.0.0.1", "http://box.example:4190", liveCLIFlags{}, Config{LiveCDPURL: "http://127.0.0.1:9222"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkLiveCookiesExposure(tt.host, tt.publicURL, tt.flags, tt.cfg)
			if (err != nil) != tt.wantErr {
				t.Errorf("checkLiveCookiesExposure(%q, %q) error = %v, wantErr %v", tt.host, tt.publicURL, err, tt.wantErr)
			}
		})
	}
}
