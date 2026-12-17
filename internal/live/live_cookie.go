package live

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/tomasz-tomczyk/crit/internal/config"
)

// stringSliceFlag collects repeated --cookie values.
type stringSliceFlag []string

func (s *stringSliceFlag) String() string { return strings.Join(*s, "; ") }

func (s *stringSliceFlag) Set(v string) error {
	*s = append(*s, v)
	return nil
}

// resolveLiveCookies merges cookie values from CLI flags and config (global +
// project). Precedence: inline flags and explicit --cookie-file override config
// file paths, but all provided sources are merged (later duplicates are left to
// the upstream). Relative cookie file paths resolve against configDir.
func resolveLiveCookies(flagCookies []string, flagCookieFile string, cfg config.Config, configDir string) (string, error) {
	var parts []string
	parts = append(parts, flagCookies...)
	if cfg.LiveCookie != "" {
		parts = append(parts, cfg.LiveCookie)
	}

	filePath := flagCookieFile
	if filePath == "" {
		filePath = cfg.LiveCookieFile
	}
	if filePath != "" {
		filePath = resolveCookieFilePath(filePath, configDir)
		fromFile, err := readLiveCookieFile(filePath)
		if err != nil {
			return "", err
		}
		if fromFile != "" {
			parts = append(parts, fromFile)
		}
	}

	return joinCookieHeader(parts), nil
}

// checkLiveCookiesExposure refuses upstream cookies when the live proxy may
// be reached over the network, directly or through a public URL.
func checkLiveCookiesExposure(host, publicURL string, f liveCLIFlags, cfg config.Config) error {
	if !config.NeedsUnauthenticatedNetworkAck(host, publicURL) {
		return nil
	}
	if len(f.cookieFlags) > 0 || f.cookieFile != "" || f.cdpURL != "" ||
		cfg.LiveCookie != "" || cfg.LiveCookieFile != "" || cfg.LiveCDPURL != "" {
		return fmt.Errorf("refusing upstream cookies with host %q and public URL %q.\n\n"+
			"  The live proxy sends --cookie, --cookie-file and --cdp-url cookies (or their\n"+
			"  live_cookie, live_cookie_file and live_cdp_url config keys) on every request,\n"+
			"  so anyone who can reach the proxy port would be logged in as you.\n"+
			"  Use a loopback --host without --public-url, or drop the cookie options", host, publicURL)
	}
	return nil
}

func resolveCookieFilePath(path, configDir string) string {
	if path == "" || filepath.IsAbs(path) {
		return path
	}
	if configDir == "" {
		return path
	}
	return filepath.Join(configDir, path)
}

func joinCookieHeader(parts []string) string {
	var out []string
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		out = append(out, p)
	}
	return strings.Join(out, "; ")
}

// readLiveCookieFile reads cookies from a file. Supports:
//   - a raw Cookie header value (one line or multiple lines joined)
//   - Netscape cookie jar lines (tab-separated); name/value columns are used
//   - comment lines starting with # (ignored), except the "#HttpOnly_"
//     prefix curl and browser exporters put on HttpOnly cookie lines
func readLiveCookieFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("reading cookie file %q: %w", path, err)
	}
	var parts []string
	for _, line := range strings.Split(string(data), "\n") {
		// Keep tabs: a jar line with an empty value ends in a tab.
		line = strings.Trim(line, " \r")
		httpOnly := strings.HasPrefix(line, "#HttpOnly_")
		line = strings.TrimPrefix(line, "#HttpOnly_")
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if name, value, ok := parseNetscapeCookieLine(line); ok {
			parts = append(parts, name+"="+value)
			continue
		}
		if httpOnly {
			// Not a jar line, so it is a comment after all.
			continue
		}
		parts = append(parts, line)
	}
	return joinCookieHeader(parts), nil
}

func parseNetscapeCookieLine(line string) (name, value string, ok bool) {
	fields := strings.Split(line, "\t")
	if len(fields) != 7 {
		return "", "", false
	}
	name = strings.TrimSpace(fields[5])
	value = strings.TrimSpace(fields[6])
	if name == "" {
		return "", "", false
	}
	return name, value, true
}

// resolveLiveCookiesWithCDP merges manual/config/file cookies with cookies read
// from a Chrome DevTools endpoint. Explicit manual cookies override CDP cookies
// with the same name.
func resolveLiveCookiesWithCDP(
	ctx context.Context,
	flagCookies []string,
	flagCookieFile string,
	flagCDPURL string,
	cfg config.Config,
	configDir string,
	origin string,
) (string, error) {
	manual, err := resolveLiveCookies(flagCookies, flagCookieFile, cfg, configDir)
	if err != nil {
		return "", err
	}
	cdpURL := resolveCDPURL(flagCDPURL, cfg.LiveCDPURL)
	if cdpURL == "" {
		return manual, nil
	}
	fromCDP, err := fetchCDPCookies(ctx, cdpURL, origin)
	if err != nil {
		if manual != "" {
			fmt.Fprintf(os.Stderr, "[crit] warning: could not read cookies from Chrome DevTools (%v); using configured cookies\n", err)
			return manual, nil
		}
		return "", err
	}
	return mergeCookieHeaders(fromCDP, manual), nil
}
