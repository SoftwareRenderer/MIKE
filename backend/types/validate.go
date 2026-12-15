package types

import (
	"errors"
	"fmt"
	"net/mail"
	"strings"
)

// charTable marks ASCII alphanumeric plus the given extras, as a lookup table for the
// validators below.
func charTable(extra ...byte) [256]bool {
	var t [256]bool
	for c := byte('0'); c <= '9'; c++ {
		t[c] = true
	}
	for c := byte('a'); c <= 'z'; c++ {
		t[c] = true
	}
	for c := byte('A'); c <= 'Z'; c++ {
		t[c] = true
	}
	for _, e := range extra {
		t[e] = true
	}
	return t
}

// allowedBranchChars marks the characters a git branch name may hold: -, _, ., / and +.
var allowedBranchChars = charTable('-', '_', '.', '/', '+')

// ValidateBranchName accepts a name that is safe to pass to git as a ref argument. The letters,
// digits and - _ . / + of allowedBranchChars are all of it: a leading '-' would read to git as an
// option such as "-f", and ".." is git range syntax and invalid in a branch name.
func ValidateBranchName(name string) error {
	if len(name) == 0 {
		return errors.New("branch name is empty")
	}
	if name[0] == '-' {
		return errors.New("branch name must not start with a hyphen")
	}
	for i := range len(name) {
		if !allowedBranchChars[name[i]] {
			return fmt.Errorf("branch name contains invalid character %q", name[i])
		}
	}
	if strings.Contains(name, "..") {
		return errors.New("branch name must not contain '..'")
	}
	return nil
}

// allowedRefChars marks the characters a client-supplied git ref may hold: ASCII alphanumeric
// plus - _ . / . It is tighter than a branch name because these refs come straight from an HTTP
// query parameter. SHAs, `HEAD`, tags and branch names pass; anything git could read as revision
// syntax or as an option (~ ^ : ? * [ ] backslash { } " ' $ ` ; space) does not.
var allowedRefChars = charTable('-', '_', '.', '/')

// ValidateGitRef accepts a client-supplied ref (the `ref` query parameter of /api/fs/read) that is
// safe to pass to git inside a `ref:path` argument. It takes allowedRefChars, and refuses a leading
// '-' (git reads an option, e.g. "--output=/tmp/pwn", which `git show` accepts), ".." (git range
// syntax), whitespace and NUL.
//
// A caller also passes "--end-of-options" to a git command that takes a rev, so a ref that slips
// through is never parsed as an option.
func ValidateGitRef(ref string) error {
	if len(ref) == 0 {
		return errors.New("ref is empty")
	}
	if ref[0] == '-' {
		return errors.New("ref must not start with a hyphen")
	}
	if strings.ContainsAny(ref, " \t\n\r\v\f\x00") {
		return errors.New("ref must not contain whitespace")
	}
	if strings.Contains(ref, "..") {
		return errors.New("ref must not contain '..'")
	}
	for i := range len(ref) {
		if !allowedRefChars[ref[i]] {
			return fmt.Errorf("ref contains invalid character %q", ref[i])
		}
	}
	return nil
}

// ValidateCommitHash requires a git object id: hexadecimal, and a length git will
// resolve. Abbreviated ids are accepted (git resolves them from 4 characters up).
//
// The value reaches git as an argument — `rev-parse --verify <hash>^{tree}`,
// `read-tree --reset -u <hash>` — so a value that is not a hash is not a late-arriving
// commit, it is a forged argument: an option-shaped one is a flag, and a rev like HEAD
// discards the task's work to restore a different commit.
func ValidateCommitHash(hash string) error {
	if hash == "" {
		return errors.New("commit hash is empty")
	}
	if len(hash) < 4 || len(hash) > 64 {
		return fmt.Errorf("commit hash %q must be 4 to 64 hexadecimal characters", hash)
	}
	for i := range len(hash) {
		c := hash[i]
		switch {
		case c >= '0' && c <= '9':
		case c >= 'a' && c <= 'f':
		case c >= 'A' && c <= 'F':
		default:
			return fmt.Errorf("commit hash %q is not a git object id", hash)
		}
	}
	return nil
}

// gitIdentityFieldMaxLen caps each half of a project's commit identity. The value reaches git as one
// `-c user.name=…` argument on every commit in the project and lands in the log of every clone of it.
const gitIdentityFieldMaxLen = 255

// gitIdentityControl reports a rune no identity may carry. A newline inside `-c user.name=…` is a
// value git reads as more than one line.
func gitIdentityControl(r rune) bool {
	return r < 0x20 || r == 0x7f
}

// ValidateGitAuthorName accepts what a project's commits may be authored as. Empty means the project
// names no name and leaves that half to this server's boot stamp.
func ValidateGitAuthorName(name string) error {
	if name == "" {
		return nil
	}
	if len(name) > gitIdentityFieldMaxLen {
		return fmt.Errorf("git author name must be at most %d characters", gitIdentityFieldMaxLen)
	}
	if strings.IndexFunc(name, gitIdentityControl) >= 0 {
		return fmt.Errorf("git author name %q contains a control character", name)
	}
	return nil
}

// ValidateGitAuthorEmail accepts the address half of a commit identity: one RFC 5322 addr-spec, and
// nothing around it — a display name belongs to the name half, and a list of addresses is not an
// identity. Empty means the project names no address.
func ValidateGitAuthorEmail(email string) error {
	if email == "" {
		return nil
	}
	if len(email) > gitIdentityFieldMaxLen {
		return fmt.Errorf("git author email must be at most %d characters", gitIdentityFieldMaxLen)
	}
	if strings.IndexFunc(email, gitIdentityControl) >= 0 {
		return fmt.Errorf("git author email %q contains a control character", email)
	}
	// The parse alone would accept `<ada@example.com>` — an angle-addr whose display name is
	// absent — so the bracket itself is refused rather than the pair of fields it hides.
	if strings.ContainsAny(email, "<>") {
		return fmt.Errorf("git author email %q is not an email address", email)
	}
	addr, err := mail.ParseAddress(email)
	if err != nil || addr.Name != "" {
		return fmt.Errorf("git author email %q is not an email address", email)
	}
	return nil
}

const assistedByLineMaxLen = 255

// gitTokenMaxLen is the ceiling ValidateGitHubToken enforces. A GitHub token is far under it, so a longer
// value is a paste of something else.
const gitTokenMaxLen = 512

// ValidateGitHubToken accepts the credential a project spends on its own GitHub server. The token's format
// is GitHub's to judge, so this refuses only what cannot travel as one header value: a control character
// would split the request, and the length ceiling stops a pasted file reaching the database.
func ValidateGitHubToken(token string) error {
	if token == "" {
		return nil
	}
	if len(token) > gitTokenMaxLen {
		return fmt.Errorf("github token must be at most %d characters", gitTokenMaxLen)
	}
	if strings.IndexFunc(token, gitIdentityControl) >= 0 {
		return errors.New("github token contains a control character")
	}
	return nil
}

// ValidateAssistedByLine accepts the trailer line a project's commits carry in place of the per-model
// lines. An empty line asks for those defaults. The line lands in the message `git commit -m` is given,
// so a newline there would make it more than the one line it is allowed to be.
func ValidateAssistedByLine(line string) error {
	if line == "" {
		return nil
	}
	if len(line) > assistedByLineMaxLen {
		return fmt.Errorf("assisted-by line must be at most %d characters", assistedByLineMaxLen)
	}
	if strings.IndexFunc(line, gitIdentityControl) >= 0 {
		return fmt.Errorf("assisted-by line %q contains a control character", line)
	}
	return nil
}
