package git

// The commit identity a commit carries: the server's own, the project's own, and the
// flag-and-environment form both are handed to git in.

// authorName and authorEmail hold the commit identity the whole server shares. An empty half means
// git falls back to whatever the repository configures. A writer holds authorMu because the server
// sets these while tasks are committing.

import (
	"strings"
	"sync"
)

var (
	authorMu    sync.RWMutex
	authorName  string
	authorEmail string
)

// SetAuthorIdentity sets the commit identity the whole server shares. An empty half leaves that half
// to git's own configuration.
func SetAuthorIdentity(name, email string) {
	authorMu.Lock()
	authorName, authorEmail = name, email
	authorMu.Unlock()
}

// ResolveAuthorIdentity returns the identity for a commit outside any project: the one configured for
// this server, with whichever half it does not set looked up through fill. The caller supplies fill
// because only the caller knows which repository the commit lands in.
func ResolveAuthorIdentity(fill func(key string) string) (name, email string) {
	return ProjectAuthorIdentity("", "", fill)
}

// ProjectAuthorIdentity is ResolveAuthorIdentity for one project: the half the project's row names
// outranks the identity this server was stamped with, and a half neither names is answered by fill.
// Screens that name a committer answer from here, so what they show is what the commit carries.
func ProjectAuthorIdentity(name, email string, fill func(key string) string) (string, string) {
	id := ProjectIdentity(name, email)
	if id.Name == "" {
		id.Name = fill("user.name")
	}
	if id.Email == "" {
		id.Email = fill("user.email")
	}
	return id.Name, id.Email
}

// AuthorIdentityFromEnv reads the commit identity from GIT_COMMITTER_NAME, GIT_COMMITTER_EMAIL,
// GIT_AUTHOR_NAME and GIT_AUTHOR_EMAIL. The committer value wins for a half when both pairs set it,
// and a half none of them sets comes back empty.
func AuthorIdentityFromEnv(lookup func(string) string) (name, email string) {
	return firstNamed(lookup, "GIT_COMMITTER_NAME", "GIT_AUTHOR_NAME"),
		firstNamed(lookup, "GIT_COMMITTER_EMAIL", "GIT_AUTHOR_EMAIL")
}

func firstNamed(lookup func(string) string, names ...string) string {
	for _, name := range names {
		if value := strings.TrimSpace(lookup(name)); value != "" {
			return value
		}
	}
	return ""
}

// GlobalConfig reads one git configuration key from the operator's own config file. It returns an
// empty string when no level sets the key and when git cannot read the file.
func GlobalConfig(key string) string {
	return configValue("config", "--global", key)
}

// RepoConfig reads one git configuration key as the repository at dir sees it: that repository's own
// config first, then the operator's, then the system's. It returns an empty string when no level sets
// the key.
func RepoConfig(dir, key string) string {
	return configValue("-C", dir, "config", key)
}

func configValue(args ...string) string {
	out, err := Command("", args...).CombinedOutput()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// AuthorIdentity returns the commit identity configured for this whole server. A project's row
// outranks either half of it; ProjectIdentity is where that layering happens.
func AuthorIdentity() (name, email string) {
	authorMu.RLock()
	defer authorMu.RUnlock()
	return authorName, authorEmail
}

// Identity is the pair a commit is authored and committed as. An empty half is left to the
// repository's own user.name or user.email.
type Identity struct {
	Name  string
	Email string
}

// serverIdentity is AuthorIdentity as an Identity.
func serverIdentity() Identity {
	name, email := AuthorIdentity()
	return Identity{Name: name, Email: email}
}

// ProjectIdentity is the identity a commit in one project carries: each half the project's row names,
// and each half it does not this server's. A project that names nothing leaves both halves to the
// repository.
func ProjectIdentity(name, email string) Identity {
	server := serverIdentity()
	if name == "" {
		name = server.Name
	}
	if email == "" {
		email = server.Email
	}
	return Identity{Name: name, Email: email}
}

// flags are the -c arguments naming this identity to git's config. An empty half sends no argument,
// so git answers that half rather than reading an empty value.
func (id Identity) flags() []string {
	var flags []string
	if id.Name != "" {
		flags = append(flags, "-c", "user.name="+id.Name)
	}
	if id.Email != "" {
		flags = append(flags, "-c", "user.email="+id.Email)
	}
	return flags
}

// envEntries are the environment half of the identity: git's own names, carrying the halves the
// identity names. A half it does not name sends no variable, which is what lets the repository's
// config answer — an empty GIT_AUTHOR_NAME is not unset to git, it is an ident git refuses.
func (id Identity) envEntries() []string {
	var entries []string
	if id.Name != "" {
		entries = append(entries, "GIT_AUTHOR_NAME="+id.Name, "GIT_COMMITTER_NAME="+id.Name)
	}
	if id.Email != "" {
		entries = append(entries, "GIT_AUTHOR_EMAIL="+id.Email, "GIT_COMMITTER_EMAIL="+id.Email)
	}
	return entries
}

// GitAuthorFlags returns the -c flags naming the identity this whole server was stamped with, and nil
// when it names neither half.
func GitAuthorFlags() []string {
	return serverIdentity().flags()
}
