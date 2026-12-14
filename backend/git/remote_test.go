package git

import "testing"

// TestParseRemoteURLReadsEveryCloneForm: the four addresses a clone may carry all name the same
// repository, and the credential a person wrote into one of them is dropped rather than carried on.
func TestParseRemoteURLReadsEveryCloneForm(t *testing.T) {
	for _, tt := range []struct{ raw, host, owner, repo, apiBase string }{
		{"https://github.com/acme/widgets.git", "github.com", "acme", "widgets", "https://api.github.com"},
		{"https://github.com/acme/widgets", "github.com", "acme", "widgets", "https://api.github.com"},
		{"https://github.com/acme/widgets.git/", "github.com", "acme", "widgets", "https://api.github.com"},
		{"https://x-access-token:ghp_leaked@github.com/acme/widgets.git", "github.com", "acme", "widgets", "https://api.github.com"},
		{"ssh://git@github.com/acme/widgets.git", "github.com", "acme", "widgets", "https://api.github.com"},
		{"ssh://git@github.com:7999/acme/widgets.git", "github.com", "acme", "widgets", "https://api.github.com"},
		{"git://github.com/acme/widgets.git", "github.com", "acme", "widgets", "https://api.github.com"},
		{"git@github.com:acme/widgets.git", "github.com", "acme", "widgets", "https://api.github.com"},
		{"GitHub.com:Acme/Widg-ets.git", "github.com", "Acme", "Widg-ets", "https://api.github.com"},
		{"git@octacode.ghe.com:acme/widgets.git", "octacode.ghe.com", "acme", "widgets", "https://octacode.ghe.com/api/v3"},
		{"https://octacode.ghe.com/acme/widgets.git", "octacode.ghe.com", "acme", "widgets", "https://octacode.ghe.com/api/v3"},
		{"https://ghe.corp.example/acme/widgets.git", "ghe.corp.example", "acme", "widgets", ""},
	} {
		got, ok := ParseRemoteURL(tt.raw)
		if !ok {
			t.Errorf("%q was refused, want the repository named", tt.raw)
			continue
		}
		want := tt.host + "/" + tt.owner + "/" + tt.repo
		if got.String() != want {
			t.Errorf("%q read as %q, want %q", tt.raw, got.String(), want)
		}
		base, isGitHub := got.APIBase()
		if base != tt.apiBase || isGitHub != (tt.apiBase != "") || got.IsGitHub() != isGitHub {
			t.Errorf("%q answers the API at %q (%v), want %q", tt.raw, base, isGitHub, tt.apiBase)
		}
	}
}

// TestAPIBaseNamesOnlyAGitHubServer: the GitHub-operated hosts are the servers a stored token may be spent
// on, so nothing that merely ends in the enterprise suffix, or merely holds it, is one.
func TestAPIBaseNamesOnlyAGitHubServer(t *testing.T) {
	for _, tt := range []struct{ host, apiBase string }{
		{"github.com", "https://api.github.com"},
		{"octacode.ghe.com", "https://octacode.ghe.com/api/v3"},
		{"ghe.com", ""},
		{".ghe.com", ""},
		{"a.b.ghe.com", ""},
		{"notghe.com", ""},
		{"evil-ghe.com", ""},
		{"api.github.com.evil.io", ""},
		{"ssh.github.com", ""},
		{"bad_label.ghe.com", ""},
		{"", ""},
	} {
		got := Remote{Host: tt.host, Owner: "acme", Repo: "widgets"}
		base, ok := got.APIBase()
		if base != tt.apiBase || ok != (tt.apiBase != "") {
			t.Errorf("host %q answers the API at %q (%v), want %q", tt.host, base, ok, tt.apiBase)
		}
		if got.IsGitHub() != ok {
			t.Errorf("host %q answers IsGitHub %v, want it to agree with the API answer", tt.host, got.IsGitHub())
		}
	}
}

// TestParseRemoteURLRefusesWhatIsNotAGitHubRepository: the local path a test clones from, a host that is
// not GitHub, and an address that holds no owner/repo pair all answer that nothing was named.
func TestParseRemoteURLRefusesWhatIsNotAGitHubRepository(t *testing.T) {
	for _, raw := range []string{
		"",
		"   ",
		"/srv/git/repo.git",
		"./relative/repo.git",
		"file:///srv/git/repo.git",
		"git@github.com:acme.git",
		"https://github.com/acme/widgets/extra.git",
		"https://github.com/",
		"https://github.com/./../etc",
		"https://user@github.com/acme/wid gets.git",
		"ftp://github.com/acme/widgets.git",
	} {
		if got, ok := ParseRemoteURL(raw); ok {
			t.Errorf("%q was read as %q, want it refused", raw, got.String())
		}
	}
}

// TestRemoteStringCarriesNoCredential: an address that authenticates by embedding a token names the
// repository when shown, and never the token.
func TestRemoteStringCarriesNoCredential(t *testing.T) {
	const secret = "ghp_leaked_secret_value"
	got, ok := ParseRemoteURL("https://oauth2:" + secret + "@github.com/acme/widgets.git")
	if !ok {
		t.Fatal("an authenticated address was refused")
	}
	if got.String() != "github.com/acme/widgets" {
		t.Errorf("String() = %q", got.String())
	}
}
