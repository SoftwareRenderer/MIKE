package git

import (
	"net/url"
	"strings"
)

// GitHubHost is github.com, the server a public repository lives on.
const GitHubHost = "github.com"

// gitHubAPIHost serves the REST API of github.com repositories. An Enterprise Cloud Server serves its own
// API under /api/v3 on its own host, so where a stored token is spent is always a host the project's own
// origin names — the exported contract is Remote.APIBase(), the only reader.
const gitHubAPIHost = "api.github.com"

// githubEnterpriseSuffix ends the clone host of a GitHub Enterprise Cloud Server: <instance>.ghe.com. Only
// one label before the suffix is a server — ghe.com itself is not one, and neither is a name delegated
// deeper under it.
const githubEnterpriseSuffix = ".ghe.com"

// RemoteName is the only remote MIKE reads or publishes to: the one the repository already carries. Nothing
// here configures a remote or invents a name, and a published branch reaches it with the operator's own
// credentials.
const RemoteName = "origin"

// Remote names the repository a project's origin points at. It carries no credential: a private HTTPS remote
// often authenticates with a token written into the address, and nothing that reads a project may carry that
// out.
type Remote struct {
	Host  string
	Owner string
	Repo  string
}

// APIBase answers where this repository's GitHub server serves its REST API. ok is false when the host is
// not a GitHub server, which is the answer that keeps a stored token home. The host is the parsed origin's
// and nothing else, so the credential has no destination beyond the repository's own server.
func (r Remote) APIBase() (string, bool) {
	switch {
	case r.Host == GitHubHost:
		return "https://" + gitHubAPIHost, true
	case isGitHubEnterpriseHost(r.Host):
		return "https://" + r.Host + "/api/v3", true
	}
	return "", false
}

// IsGitHub reports whether this remote is a GitHub server, which is what makes the draft pull request an
// answer a project can give.
func (r Remote) IsGitHub() bool { _, ok := r.APIBase(); return ok }

// isGitHubEnterpriseHost accepts the <instance>.ghe.com form and nothing beside it. The address is about to
// be placed in a URL this server builds, so the label is checked rather than trusted.
func isGitHubEnterpriseHost(host string) bool {
	instance, ok := strings.CutSuffix(host, githubEnterpriseSuffix)
	return ok && instance != "" && !strings.Contains(instance, ".") && validRemoteSegment(instance, "-")
}

// String is the address without its credential, safe to show a person.
func (r Remote) String() string {
	if r.Host == "" {
		return ""
	}
	return r.Host + "/" + r.Owner + "/" + r.Repo
}

// OriginRemote reads the project's origin and names the repository behind it. ok is false when the
// repository has no origin or its address is not an owner/repo form — a local path a test clones from,
// for instance, which has no host to name.
func OriginRemote(dir string) (Remote, bool) {
	out, err := Command(dir, "remote", "get-url", RemoteName).Output()
	if err != nil {
		return Remote{}, false
	}
	return ParseRemoteURL(strings.TrimSpace(string(out)))
}

// ParseRemoteURL reads the host, owner and repository out of the four spellings a clone may carry: https,
// ssh://, the scp-like git@host:owner/repo form, and git://. Anything written before the host — a user, a
// token — is dropped here rather than carried on.
func ParseRemoteURL(raw string) (Remote, bool) {
	raw = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(raw), "/"))
	if raw == "" || strings.ContainsAny(raw, " \t\r\n") {
		return Remote{}, false
	}

	host, path, ok := splitRemoteAddress(raw)
	if !ok {
		return Remote{}, false
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if i := strings.IndexByte(host, ':'); i >= 0 {
		host = host[:i]
	}
	if host == "" || strings.ContainsAny(host, "@/?#") || !validRemoteSegment(host, ".-") {
		return Remote{}, false
	}

	path = strings.TrimSuffix(path, ".git")
	owner, repo, ok := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	if !ok || repo == "" || strings.Contains(repo, "/") {
		return Remote{}, false
	}
	if !validRemoteSegment(owner, ".-_") || !validRemoteSegment(repo, ".-_") {
		return Remote{}, false
	}
	return Remote{Host: host, Owner: owner, Repo: repo}, true
}

// splitRemoteAddress separates the host from the repository path for every spelling ParseRemoteURL accepts.
func splitRemoteAddress(raw string) (host, path string, ok bool) {
	if scheme, _, isScheme := strings.Cut(raw, "://"); isScheme {
		switch scheme {
		case "https", "http", "ssh", "git":
		default:
			return "", "", false
		}
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			return "", "", false
		}
		return u.Hostname(), u.Path, u.Path != ""
	}
	// The scp-like form: [user@]host:path. A colon marks it, and a slash ahead of that colon makes this a
	// local path instead.
	afterUser := raw
	if _, user, found := strings.Cut(raw, "@"); found {
		afterUser = user
	}
	colon := strings.IndexByte(afterUser, ':')
	if colon < 0 {
		return "", "", false
	}
	if slash := strings.IndexByte(afterUser, '/'); slash >= 0 && slash < colon {
		return "", "", false
	}
	host, path, found := strings.Cut(afterUser, ":")
	return host, path, found && host != ""
}

// validRemoteSegment accepts the characters a host, an owner or a repository name may carry. These values
// are about to be placed in a URL this server builds.
func validRemoteSegment(s, extra string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	for i := range len(s) {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case strings.IndexByte(extra, c) >= 0:
		default:
			return false
		}
	}
	return true
}
