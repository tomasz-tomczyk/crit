package vcs

import "testing"

func TestShortSHA(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"abc1234567890", "abc1234"},
		{"abc1234", "abc1234"},
		{"ab", "ab"},
		{"", ""},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			if got := ShortSHA(tc.in); got != tc.want {
				t.Errorf("ShortSHA(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
