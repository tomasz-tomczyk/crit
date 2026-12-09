package vcs

// ShortSHA returns the first 7 characters of sha for display, or sha itself
// when it is shorter.
func ShortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}
