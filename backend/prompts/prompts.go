// Package prompts renders the LLM prompt templates and discovers agent skills, keeping template loading
// and path resolution out of the execution loop. The rules for which copy of a template answers live in
// layer.go and overlay.go.
package prompts

import (
	"io"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"text/template"
	"time"

	"mike/backend/fsutil"
)

// PromptData holds the variables passed to system prompt templates. text/template selects these by
// name, so a field no Go file reads is still live when a template asks for it — prompts/base.tmpl and
// every translation pack's copy of it are the readers named below. The one exception is Locale, which
// overlay_test.go keeps unread.
type PromptData struct {
	WorktreePath     string
	TaskID           string // base.tmpl's task-specific notes path
	TaskCreationDate string // e.g. "2025-07-08", from TaskDate
	PlanMode         bool   // base.tmpl's gate on the plan-mode sub-template
	ExploreMode      bool   // base.tmpl's gate on the explore-mode sub-template
	Tools            []ToolInfo
	AgentsMd         string  // contents of AGENTS.md from worktree root, empty if not found
	Skills           []Skill // base.tmpl's skill list: name, description, and location
	Summary          string  // base.tmpl's prior conversation summary
	Locale           string  `json:"-"` // which overlay pack rendered; no template reads it
}

// dateLayout is the day the system prompt dates the task's work by.
const dateLayout = "2006-01-02"

// TaskDate renders a task row's creation time as the date base.tmpl's task-creation line shows. The
// prompt carries the day the task began rather than the clock of the call that rendered it, so a run
// that crosses midnight, or one resumed days later, names the same date every time. A row storing no
// creation time is dated today rather than rendering year 1.
func TaskDate(createdAt time.Time) string {
	if createdAt.IsZero() {
		return time.Now().UTC().Format(dateLayout)
	}
	return createdAt.UTC().Format(dateLayout)
}

// ToolInfo holds the name and description of a tool for rendering in prompts.
type ToolInfo struct {
	Name        string // base.tmpl's tool heading
	Description string // base.tmpl's tool line
}

// Skill holds the metadata of a discovered skill for rendering in prompts.
type Skill struct {
	Name        string // skill name from frontmatter; base.tmpl's heading
	Description string // skill description from frontmatter; base.tmpl's line
	Location    string // the path base.tmpl tells the agent to open
}

// ProjectSkillsSubdir is the project directory's skill packages, used by both the prompt's scan and
// the sandbox's mount.
const ProjectSkillsSubdir = ".agents/skills"

// ProjectSkillsDir returns a project's skill-package directory; empty when it has no path.
func ProjectSkillsDir(projectPath string) string {
	if strings.TrimSpace(projectPath) == "" {
		return ""
	}
	return filepath.Join(projectPath, ProjectSkillsSubdir)
}

// Skill origins are the tags that tell two same-named skills apart.
const (
	SkillOriginBundled = "bundled"
	SkillOriginProject = "project"
)

// SkillRoot is one directory of skill packages, and the path an agent must read them through.
type SkillRoot struct {
	Dir string // empty scans nothing
	// Reported instead of Dir when the agent cannot read the host path.
	Prefix string
	// Prompt text only, never a path.
	Origin string
}

// funcs are helper template functions.
var funcs = template.FuncMap{
	"inc": func(i int) int { return i + 1 },
}

// FuncMap returns a copy of the helper functions every prompt template is parsed with.
//
// It is exported for one reason: an unregistered function is a *parse* error in text/template,
// so anything that checks a template before the renderer runs has to know these names or it
// refuses a program the renderer accepts. A translation pack ships exactly such templates
// (capabilities.i18n.prompts_dir), and its install-time check parses with this map — see
// validateI18N in backend/extensions. Callers must not execute the results they parse with it.
func FuncMap() template.FuncMap {
	fm := make(template.FuncMap, len(funcs))
	maps.Copy(fm, funcs)
	return fm
}

// promptDir resolves the prompts directory, which both overrides the compiled-in templates and holds the
// bundled skills. Tests override it.
var promptDir = func() string {
	return resolvePromptDir()
}

// resolvePromptDir is promptDir's default: the first of the executable's directory and the current
// working directory that holds .tmpl files, so an installed binary reads the copy beside it and `go run`
// reads the source tree. With neither, the relative path answers.
func resolvePromptDir() string {
	candidates := []string{}

	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(exe), "prompts"))
	}

	if cwd, err := os.Getwd(); err == nil {
		candidates = append(candidates, filepath.Join(cwd, "prompts"))
	}

	for _, dir := range candidates {
		matches, err := filepath.Glob(filepath.Join(dir, "*.tmpl"))
		if err == nil && len(matches) > 0 {
			return dir
		}
	}

	return "prompts"
}

// SkillsDir returns the absolute path of the prompts/skills/ directory, or "" when it does not exist.
func SkillsDir() string {
	skillsDir := filepath.Join(promptDir(), "skills")
	if _, err := os.Stat(skillsDir); err != nil {
		return ""
	}
	return skillsDir
}

// Only the frontmatter block is wanted, and these bytes come out of a repository.
const skillReadLimit = 64 << 10

// DiscoverSkills scans each root one level deep for a directory holding a SKILL.md whose frontmatter
// names it. A missing root is not an error, and a repeated name gains a tag instead of dropping a
// package.
func DiscoverSkills(roots ...SkillRoot) []Skill {
	var skills []Skill
	taken := map[string]bool{}
	for _, root := range roots {
		// An absolute root keeps the advertised path from depending on the agent's working directory.
		dir, _, ok := fsutil.RootForms(root.Dir)
		if !ok {
			continue
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			// A symlinked package is a link, not a directory, so it is skipped.
			if !entry.IsDir() {
				continue
			}
			data, ok := readSkillFile(filepath.Join(dir, entry.Name(), "SKILL.md"), dir)
			if !ok {
				continue
			}
			name, description := parseSkillFrontmatter(data)
			if name == "" || description == "" {
				continue
			}

			loc := filepath.Join(dir, entry.Name(), "SKILL.md")
			if root.Prefix != "" {
				loc = filepath.Join(root.Prefix, entry.Name(), "SKILL.md")
			}

			skills = append(skills, Skill{
				Name:        uniqueSkillName(taken, name, entry.Name(), root.Origin),
				Description: description,
				Location:    loc,
			})
		}
	}

	// Sorted by name, so the same directory tree lists the same way on every run.
	for i := range len(skills) {
		for j := i + 1; j < len(skills); j++ {
			if skills[i].Name > skills[j].Name {
				skills[i], skills[j] = skills[j], skills[i]
			}
		}
	}

	return skills
}

// The file comes from a repository checkout, so it must resolve to a regular file inside the root,
// and the read is capped.
func readSkillFile(path, root string) ([]byte, bool) {
	inside, err := fsutil.Contained(path, []string{root})
	if err != nil {
		return nil, false
	}
	f, _, err := fsutil.OpenChecked(inside)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, skillReadLimit))
	if err != nil {
		return nil, false
	}
	return data, true
}

// A display name no other skill in the list carries: tagged by origin, then directory, then a count.
func uniqueSkillName(taken map[string]bool, name, dirName, origin string) string {
	if !taken[name] {
		taken[name] = true
		return name
	}
	for i := 0; ; i++ {
		tag := strconv.Itoa(i)
		switch i {
		case 0:
			tag = origin
		case 1:
			tag = dirName
		}
		if tag == "" || tag == name {
			continue
		}
		candidate := name + " (" + tag + ")"
		if !taken[candidate] {
			taken[candidate] = true
			return candidate
		}
	}
}

// parseSkillFrontmatter extracts the name and description from YAML frontmatter
// in a SKILL.md file. Expects frontmatter delimited by --- at the start of the file.
func parseSkillFrontmatter(data []byte) (name, description string) {
	text := string(data)

	if !strings.HasPrefix(text, "---") {
		return "", ""
	}

	rest := text[3:]
	// The opening --- may carry \r from a SKILL.md written on Windows.
	if strings.HasPrefix(rest, "\r\n") {
		rest = rest[2:]
	} else if strings.HasPrefix(rest, "\n") {
		rest = rest[1:]
	}

	frontmatter, _, found := strings.Cut(rest, "\n---")
	if !found {
		return "", ""
	}

	for line := range strings.SplitSeq(frontmatter, "\n") {
		line = strings.TrimSpace(line)
		if after, ok := strings.CutPrefix(line, "name:"); ok {
			name = strings.TrimSpace(after)
			name = stripQuotes(name)
		} else if after, ok := strings.CutPrefix(line, "description:"); ok {
			description = strings.TrimSpace(after)
			description = stripQuotes(description)
		}
	}

	return name, description
}

// stripQuotes removes matching surrounding quotes (double or single) from a string.
func stripQuotes(s string) string {
	if len(s) >= 2 && s[0] == s[len(s)-1] {
		if s[0] == '"' || s[0] == '\'' {
			return s[1 : len(s)-1]
		}
	}
	return s
}

// RenderSystemPrompt renders the system prompt from the core templates.
//
// Every core template is parsed, because base.tmpl calls the plan-mode and explore-mode
// sub-templates; a pack's templates are then laid over them by name (see overlay.go), and core
// answers for the ones a pack left alone.
func RenderSystemPrompt(data PromptData) (string, error) {
	if data.Locale == "" {
		data.Locale = ActiveLocale()
	}
	names, err := coreGlob()
	if err != nil {
		return "", err
	}
	// Render by name: Execute() would render the alphabetically-first file, so
	// a new template could hijack the system prompt.
	return renderSet(names, "base.tmpl", data)
}

// MergeConflictData holds the variables for the merge conflict resolution prompt. merge_conflict.tmpl
// selects each of these by name.
type MergeConflictData struct {
	TaskBranch      string
	TargetBranch    string
	ReviewContext   string   // what each request_review reported; when empty the two fields below are used instead
	TaskTitle       string   // merge_conflict.tmpl's task line
	TaskDescription string   // merge_conflict.tmpl's description line, used when ReviewContext is empty
	ConflictedFiles []string // list of conflicted file paths
}

// RenderMergeConflictPrompt renders the merge conflict resolution prompt.
//
// Parsed with FuncMap like every other entry point: a pack template using `inc` is accepted
// at install (validateI18N parses with FuncMap) and would otherwise fail here at render.
func RenderMergeConflictPrompt(data MergeConflictData) (string, error) {
	return render("merge_conflict.tmpl", data)
}

// SummarizeData holds the variables for the context summarization prompt. summarize.tmpl and
// summarize_user.tmpl select these by name.
type SummarizeData struct {
	ChatHistory     string // summarize_user.tmpl's <chat_history>
	PreviousSummary string // summary from a prior summarization, empty if first
	Interrupted     bool   // summarize_user.tmpl's switch to the cut-off instructions
}

// RenderSummarizePrompt renders the context summarization prompt pair: the
// system prompt (summarization instructions) and the user message (previous
// summary + chat history).
func RenderSummarizePrompt(data SummarizeData) (string, string, error) {
	return renderPair("summarize.tmpl", "summarize_user.tmpl", data)
}

// AnswerQuestionData is the input for the automated answer prompt. answer_question.tmpl and
// answer_question_user.tmpl select these by name.
type AnswerQuestionData struct {
	ParentTitle  string   // answer_question.tmpl's title line
	ParentPrompt string   // answer_question.tmpl's context block
	Questions    []string // answer_question_user.tmpl's numbered list, in the order asked
}

// RenderAnswerQuestionPrompt renders the automated answer prompt pair: the
// system prompt (parent context + answer format) and the user message (the
// numbered questions). The questions live in the user message because some
// chat templates reject system-only requests.
func RenderAnswerQuestionPrompt(data AnswerQuestionData) (string, string, error) {
	return renderPair("answer_question.tmpl", "answer_question_user.tmpl", data)
}

// CommitMessageData is the input for the commit-message prompt.
type CommitMessageData struct {
	Conversation string // commit_message_user.tmpl's transcript, already rendered as text
}

// RenderCommitMessagePrompt renders the commit-message prompt pair: the system prompt (what a message
// the model writes must look like) and the user message (the conversation).
func RenderCommitMessagePrompt(data CommitMessageData) (string, string, error) {
	return renderPair("commit_message.tmpl", "commit_message_user.tmpl", data)
}

// renderPair renders a prompt's two halves: the system template, and the user message that carries
// what the system message may not hold on its own.
func renderPair(systemFile, userFile string, data any) (string, string, error) {
	system, err := render(systemFile, data)
	if err != nil {
		return "", "", err
	}
	user, err := render(userFile, data)
	if err != nil {
		return "", "", err
	}
	return system, user, nil
}
