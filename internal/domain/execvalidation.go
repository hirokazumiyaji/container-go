package domain

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ValidateCommandArgument rejects argv elements the container CLI cannot
// carry: a NUL byte cannot cross an exec boundary and invalid UTF-8 cannot be
// reproduced by JSON diagnostics. Callers wrap the returned error with the
// option or strategy name and argument index without echoing the value.
func ValidateCommandArgument(arg string) error {
	if strings.ContainsRune(arg, 0) {
		return fmt.Errorf("must not contain NUL bytes")
	}
	if !utf8.ValidString(arg) {
		return fmt.Errorf("must be valid UTF-8")
	}
	return nil
}

var execUserRE = regexp.MustCompile(`^[a-zA-Z0-9._][a-zA-Z0-9._-]*(:[a-zA-Z0-9._-]+)?$`)

// ValidUser reports whether user is a "name", "uid", or "uid:gid" style user
// accepted by both container creation options and readiness exec probes.
func ValidUser(user string) bool {
	return execUserRE.MatchString(user)
}

// ValidAbsoluteWorkdir reports whether dir is an absolute container working
// directory without control characters or invalid UTF-8.
func ValidAbsoluteWorkdir(dir string) bool {
	return strings.HasPrefix(dir, "/") && !strings.ContainsAny(dir, "\r\n\x00") && utf8.ValidString(dir)
}

// ValidateEnvKey enforces the environment variable name grammar shared by
// container and exec environment files.
func ValidateEnvKey(k string) error {
	if k == "" {
		return fmt.Errorf("must not be empty")
	}
	if !utf8.ValidString(k) {
		return fmt.Errorf("must be valid UTF-8")
	}
	if strings.HasPrefix(k, "#") {
		return fmt.Errorf("must not start with '#'")
	}
	// Docker strips a UTF-8 BOM from the first env-file line. Reject it
	// here rather than allowing a key to be silently renamed or treated
	// as a comment.
	if strings.HasPrefix(k, "\uFEFF") {
		return fmt.Errorf("must not start with a byte-order mark")
	}
	for _, r := range k {
		switch {
		case r == '=':
			return fmt.Errorf("must not contain '='")
		case r == 0:
			return fmt.Errorf("must not contain NUL")
		case r == '\n' || r == '\r':
			return fmt.Errorf("must not contain line breaks")
		case unicode.IsSpace(r):
			return fmt.Errorf("must not contain whitespace")
		case unicode.IsControl(r):
			return fmt.Errorf("must not contain control characters")
		}
	}
	return nil
}

// ValidateEnvValue enforces the environment variable value grammar shared by
// container and exec environment files.
func ValidateEnvValue(v string) error {
	if !utf8.ValidString(v) {
		return fmt.Errorf("must be valid UTF-8")
	}
	for _, r := range v {
		switch {
		case r == 0:
			return fmt.Errorf("must not contain NUL")
		case r == '\n' || r == '\r' || r == '\u2028' || r == '\u2029':
			return fmt.Errorf("must not contain line breaks")
		case unicode.IsControl(r):
			return fmt.Errorf("must not contain control characters")
		}
	}
	return nil
}
