package types

import (
	"regexp"
	"strconv"
	"strings"
)

// MaxBranchName is the maximum length for any git branch name.
const MaxBranchName = 50

// TaskBranchPrefix is the branch namespace every task branch lives in.
const TaskBranchPrefix = "task/"

// branchSlugMaxLen is the longest title slug that still fits behind
// TaskBranchPrefix inside MaxBranchName.
const branchSlugMaxLen = MaxBranchName - len(TaskBranchPrefix)

// TaskBranchSuffixLen is the length of the random tail a task branch carries when the name it wanted was
// already taken (task/<slug>-<random6>). exec writes it; taskBranchTailedRe and TaskBranchSlugPrefix read
// the tailed and the tail-less shape.
const TaskBranchSuffixLen = 6

// taskBranchSuffixChars is the alphabet of the random tail, exactly the charset taskBranchTailedRe parses.
const taskBranchSuffixChars = "abcdefghijklmnopqrstuvwxyz0123456789"

// RandomTaskBranchSuffix is the tail freeBranchName appends when the name a task wanted was already taken.
func RandomTaskBranchSuffix() string {
	b := make([]byte, TaskBranchSuffixLen)
	for i := range b {
		b[i] = taskBranchSuffixChars[secureIndex(len(taskBranchSuffixChars))]
	}
	return string(b)
}

// IsValidTaskBranchTail reports whether tail has the shape MIKE appends to a collision name.
func IsValidTaskBranchTail(tail string) bool {
	if len(tail) != TaskBranchSuffixLen {
		return false
	}
	for _, r := range tail {
		if !strings.ContainsRune(taskBranchSuffixChars, r) {
			return false
		}
	}
	return true
}

// BranchNameMaxWords is the longest name a model may choose for a task's branch. The same constant fills
// the prompt's sentence and BranchNameSlug's check, so what is asked for and what is accepted cannot
// disagree.
const BranchNameMaxWords = 5

// branchNameBudget is the longest slug BranchNameSlug accepts: behind TaskBranchPrefix it leaves room for the
// '-' and the collision tail, so a name built from it is legal without being cut — which is why a longer slug
// is refused rather than shortened. It also stays under the length of a whole object id.
const branchNameBudget = MaxBranchName - len(TaskBranchPrefix) - 1 - TaskBranchSuffixLen

// Slugify turns s into a lowercase slug of ASCII letters and digits
func Slugify(s string, maxLen int) string {
	var result []rune
	for _, r := range strings.ToLower(s) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			result = append(result, r)
		case len(result) > 0 && result[len(result)-1] != '-':
			result = append(result, '-')
		}
	}
	out := strings.Trim(string(result), "-")
	if maxLen > 0 && len(out) > maxLen {
		out = out[:maxLen]
	}
	return out
}

// SlugifyBranchName is the slug of a task title as it appears inside a task
// branch name — e.g. "Fix login bug #123" → "fix-login-bug-123". The result is
// capped so TaskBranchPrefix+slug fits within MaxBranchName, and can never
// start with '-' (see ValidateBranchName: a leading '-' would read as a git
// option). It truncates, which is what a name recovered from history needs; a
// fresh name a model chose is judged by BranchNameSlug, which never does.
func SlugifyBranchName(title string) string {
	return Slugify(title, branchSlugMaxLen)
}

// branchNameBodyRe is the shape Slugify leaves behind: lowercase letters and digits in hyphen-joined
// runs. It is the shape BranchNameSlug accepts and the shape TaskBranchSlugPrefix recognizes, so the
// judge and the parser cannot drift apart.
var branchNameBodyRe = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// BranchNameSlug judges one line of a model's answer as the name for a task's branch, and returns the slug or
// "". Nothing is shortened: a truncated answer would hand the branch words the model did not choose.
//
// A line is accepted when it holds 1..BranchNameMaxWords words — counted on what the model wrote, so "CI/CD"
// is one word though it slugs to two — and what Slugify leaves of it is a ref that can still carry the tail.
func BranchNameSlug(line string) string {
	words := strings.Fields(line)
	if len(words) == 0 || len(words) > BranchNameMaxWords {
		return ""
	}
	slug := Slugify(line, 0)
	if len(slug) > branchNameBudget || !branchNameBodyRe.MatchString(slug) {
		return "" // the empty slug fails the shape too
	}
	return slug
}

// taskBranchTailedRe matches a task branch carrying its random tail: task/<slug>-<random>.
var taskBranchTailedRe = regexp.MustCompile(
	`^(` + regexp.QuoteMeta(TaskBranchPrefix) + `.+)-[a-z0-9]{` + strconv.Itoa(TaskBranchSuffixLen) + `}$`,
)

// TaskBranchSlugPrefix returns the slug prefix ("task/<slug>-") of a branch MIKE named, or "" when the branch
// holds nothing a slug can hold. It answers for both shapes the writer emits, with and without the tail.
//
// A final word of TaskBranchSuffixLen characters makes the result ambiguous.
func TaskBranchSlugPrefix(branch string) string {
	if m := taskBranchTailedRe.FindStringSubmatch(branch); len(m) >= 2 {
		return m[1] + "-"
	}
	body := strings.TrimPrefix(branch, TaskBranchPrefix)
	if body == branch || !branchNameBodyRe.MatchString(body) {
		return ""
	}
	return branch + "-"
}
