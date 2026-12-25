package types

import (
	"strings"
	"testing"
)

// TestSlugify is the one slugifier every name MIKE derives from user text goes through: lowercase
// ASCII letters and digits, runs of anything else collapsed to a single '-', and nothing left at either
// end. Non-ASCII letters are dropped, not transliterated — they act as word separators, which is why
// "café" becomes "caf".
func TestSlugify(t *testing.T) {
	for in, want := range map[string]string{
		"Fix login bug #123": "fix-login-bug-123",
		"a  b":               "a-b",
		"a--b":               "a-b",
		"a__b":               "a-b",
		"a /b/ c":            "a-b-c",
		"/a/b/c":             "a-b-c", // leading separator dropped
		"foo/":               "foo",   // trailing separator dropped
		"Foo Bar":            "foo-bar",
		"Ünïcode!":           "n-code",
		"café-au-lait":       "caf-au-lait",
		"":                   "",
		"   ":                "",
	} {
		if got := Slugify(in, 0); got != want {
			t.Errorf("Slugify(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestSlugifyMaxLen pins the cap, and the project-ID usage of it: maxLen <= 0 never truncates, and a
// positive maxLen is the length the slug ends at.
func TestSlugifyMaxLen(t *testing.T) {
	long := strings.Repeat("a", 300)
	for _, tc := range []struct {
		in          string
		maxLen      int
		want        string
		wantUnbound bool
	}{
		{in: long, maxLen: 0, wantUnbound: true},
		{in: long, maxLen: -1, wantUnbound: true},
		{in: "aaa bbb ccc", maxLen: 7, want: "aaa-bbb"},
	} {
		got := Slugify(tc.in, tc.maxLen)
		if tc.wantUnbound {
			if len(got) != len(tc.in) {
				t.Errorf("Slugify(long, %d) len = %d, want the untruncated %d", tc.maxLen, len(got), len(tc.in))
			}
			continue
		}
		if got != tc.want {
			t.Errorf("Slugify(%q, %d) = %q, want %q", tc.in, tc.maxLen, got, tc.want)
		}
	}
}

// TestSlugifyBranchNameNamesASafeRef pins what a title slug may become inside a branch name. The slug
// reaches git as part of `git branch --list task/<slug>-*` and as the name a branch is created with, so
// it must never start with '-' (git would read the name as an option), must always be a ref this repo
// accepts, and must stay short enough for TaskBranchPrefix plus the random tail to fit MaxBranchName.
// A title holding nothing but separators has no slug at all.
func TestSlugifyBranchNameNamesASafeRef(t *testing.T) {
	const longTitle = "Fix a very long bug description that exceeds the maximum allowed branch name length limit"
	for _, tc := range []struct {
		title string
		// want is the exact slug, for the titles whose shape is the point; "" with wantExact set is
		// the nothing-survives case.
		want      string
		wantExact bool
	}{
		{title: "###", want: "", wantExact: true},
		{title: "---", want: "", wantExact: true},
		{title: "-", want: "", wantExact: true},
		{title: "", want: "", wantExact: true},
		{title: "!!!fix!!!", want: "fix", wantExact: true},
		{title: "Fix login", want: "fix-login", wantExact: true},
		{title: "-fix login", want: "fix-login", wantExact: true},
		{title: "  -fix", want: "fix", wantExact: true},
		{title: "---fix", want: "fix", wantExact: true},
		{title: "-123", want: "123", wantExact: true},
		{title: "-a-b-c", want: "a-b-c", wantExact: true},
		{title: "123 fix", want: "123-fix", wantExact: true},
		{title: "Fix login bug #123"},
		{title: "Merge: a/b [urgent]?"},
		{title: "~~~"},
		{title: "- leading"},
		{title: "tab\tsep"},
		{title: "a^b"},
		{title: "a~1"},
		{title: "a*b"},
		{title: "a[b"},
		{title: `a\b`},
		{title: "a:b"},
		{title: "a?b"},
		{title: "  "},
		{title: "ok"},
		{title: longTitle},
	} {
		slug := SlugifyBranchName(tc.title)
		if tc.wantExact && slug != tc.want {
			t.Errorf("SlugifyBranchName(%q) = %q, want %q", tc.title, slug, tc.want)
		}
		if strings.HasPrefix(slug, "-") {
			t.Errorf("SlugifyBranchName(%q) = %q, which git would read as an option", tc.title, slug)
		}
		if len(TaskBranchPrefix+slug) > MaxBranchName {
			t.Errorf("SlugifyBranchName(%q) = %q: task/%s is %d chars, want <= %d",
				tc.title, slug, slug, len(TaskBranchPrefix+slug), MaxBranchName)
		}
		if err := ValidateBranchName(TaskBranchPrefix + slug); err != nil {
			t.Errorf("SlugifyBranchName(%q) = %q rejected as a ref: %v", tc.title, slug, err)
		}
	}
}

// TestBranchNameSlug pins the judge a model's answer goes through before it becomes a branch name. Every
// refusal is a name the operator would read in git log without the model having chosen it, so the function
// shortens nothing: it answers with a slug or with nothing.
func TestBranchNameSlug(t *testing.T) {
	const (
		word6  = "abcdef" // five of these fill branchNameBudget without passing it
		toLong = "a-very-long-single-branch-name-that-goes-past-the-budget"
	)
	for line, want := range map[string]string{
		"fix login":                      "fix-login",
		"Fix login":                      "fix-login",
		"fix":                            "fix",
		"  fix   login  ":                "fix-login", // the count is of words, not of spaces
		"fix login\nbug":                 "fix-login-bug",
		`"fix login bug"`:                "fix-login-bug", // the quotes are chatter, not part of the name
		"Fix login bug #123":             "fix-login-bug-123",
		"CI/CD pipeline":                 "ci-cd-pipeline", // one word the model wrote, two slug segments
		"123 456":                        "123-456",
		"-fix login":                     "fix-login",
		word6 + " " + word6:              "abcdef-abcdef",
		"a..b":                           "a-b",
		"":                               "",
		"   ":                            "",
		"###":                            "", // nothing survives the slugifier
		"~~~":                            "",
		"バグを修正する":                        "", // a non-ASCII answer leaves nothing either
		"fix login bug now today please": "", // BranchNameMaxWords + 1
		strings.Repeat("word ", BranchNameMaxWords+1): "",
		toLong:                                  "", // over branchNameBudget, and refused rather than cut
		strings.Repeat("a", branchNameBudget+1): "",
	} {
		if got := BranchNameSlug(line); got != want {
			t.Errorf("BranchNameSlug(%q) = %q, want %q", line, got, want)
		}
	}

	t.Run("an accepted slug is a ref and leaves room for the tail", func(t *testing.T) {
		for _, line := range []string{
			"fix login bug #123", strings.Repeat(word6+" ", BranchNameMaxWords-1) + word6,
			strings.Repeat("a", branchNameBudget), "123", "a-b",
		} {
			slug := BranchNameSlug(line)
			if slug == "" {
				t.Errorf("BranchNameSlug(%q) = \"\", want it accepted", line)
				continue
			}
			if len(TaskBranchPrefix+slug)+1+TaskBranchSuffixLen > MaxBranchName {
				t.Errorf("BranchNameSlug(%q) = %q: task/%s cannot carry the collision tail inside %d",
					line, slug, slug, MaxBranchName)
			}
			if err := ValidateBranchName(TaskBranchPrefix + slug); err != nil {
				t.Errorf("BranchNameSlug(%q) = %q rejected as a ref: %v", line, slug, err)
			}
		}
	})
}

func TestTaskBranchMatchesBase(t *testing.T) {
	tests := []struct {
		branch string
		base   string
		want   bool
	}{
		{branch: "task/fix-login-bug", base: "task/fix-login-bug", want: true},
		{branch: "task/fix-login-bug-abc123", base: "task/fix-login-bug", want: true},
		{branch: "task/fix-login-bug-abc1234", base: "task/fix-login-bug", want: false},
		{branch: "task/fix-login-bug-ABC123", base: "task/fix-login-bug", want: false},
		{branch: "task/fix-login-bug", base: "task/other", want: false},
		{branch: "task/frost-amber-quartz", base: "task/frost-amber", want: true},
		{branch: "task/frost-amber-quartz", base: "task/frost-amber-quartz", want: true},
		{branch: "task/frost-amber-quartz-abc123", base: "task/frost-amber-quartz", want: true},
	}
	for _, test := range tests {
		if got := TaskBranchMatchesBase(test.branch, test.base); got != test.want {
			t.Errorf("TaskBranchMatchesBase(%q, %q) = %v, want %v", test.branch, test.base, got, test.want)
		}
	}
}

func TestIsValidTaskBranchTail(t *testing.T) {
	tests := []struct {
		tail string
		want bool
	}{
		{tail: "abc123", want: true},
		{tail: "zimxpq", want: true},
		{tail: "ABC123", want: false},
		{tail: "abc1234", want: false},
		{tail: "abc-23", want: false},
		{tail: "", want: false},
	}
	for _, tc := range tests {
		if got := IsValidTaskBranchTail(tc.tail); got != tc.want {
			t.Errorf("IsValidTaskBranchTail(%q) = %v, want %v", tc.tail, got, tc.want)
		}
	}
}
