package httpapi

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"agentflow/internal/domain"
	"agentflow/internal/runtime"
)

func clarifySessionBase() string {
	if override := strings.TrimSpace(os.Getenv("AGENTFLOW_CLARIFY_SESSION_DIR")); override != "" {
		return override
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		home = os.TempDir()
	}
	return filepath.Join(home, ".agentflow", "clarify-sessions")
}

func clarifyCLIHome(userID int64) string {
	return filepath.Join(clarifySessionBase(), strconv.FormatInt(userID, 10), "home")
}

// Older assessments have no owner metadata. Only resume those when the
// conversation actually exists inside the current responsible user's HOME.
func canResumeClarifySession(homeDir, sessionID string, sessionUserID, userID int64) bool {
	if sessionUserID != 0 && sessionUserID != userID {
		return false
	}
	if sessionID == "" || strings.ContainsAny(sessionID, `/\\*?[]`) || sessionID == "." || sessionID == ".." {
		return false
	}
	files, err := filepath.Glob(filepath.Join(homeDir, ".codebuddy", "projects", "*", sessionID+".jsonl"))
	if err != nil {
		return false
	}
	for _, file := range files {
		if info, err := os.Stat(file); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
			return true
		}
	}
	return false
}

// CodeBuddy can report a missing resume conversation but still exit with 0.
// Inspect error envelopes as well as the OS exit status so the caller can
// rebuild the conversation from stored history instead of retrying resume.
func clarifySessionOutputError(output string) error {
	for _, line := range strings.Split(output, "\n") {
		var event struct {
			Type    string `json:"type"`
			IsError bool   `json:"is_error"`
		}
		if json.Unmarshal([]byte(line), &event) != nil || (event.Type != "error" && !(event.Type == "result" && event.IsError)) {
			continue
		}
		lower := strings.ToLower(line)
		if strings.Contains(lower, "sessionnotfounderror") || strings.Contains(lower, "no conversation found with session id") {
			return fmt.Errorf("Clarification session does not exist and cannot be resumed")
		}
	}
	return nil
}

func clarifyWorkspaceDir(userID int64, key string) string {
	key = filepath.Base(strings.TrimSpace(key))
	if key == "" || key == "." || key == ".." {
		key = "draft"
	}
	return filepath.Join(clarifySessionBase(), strconv.FormatInt(userID, 10), "ws", key)
}

func ensureClarifySessionDirs(userID int64) error {
	return os.MkdirAll(filepath.Join(clarifyCLIHome(userID), "tmp"), 0o700)
}

func ensureClarifyWorkspace(userID int64, key string) (string, error) {
	dir := clarifyWorkspaceDir(userID, key)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

func resetClarifyWorkspaceLinks(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		info, err := os.Lstat(path)
		if err != nil {
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 {
			_ = os.Remove(path)
		}
	}
}

// materializeClarifyRepo places a real directory tree at dest so CodeBuddy
// Read/Grep/Glob can see the files. Out-of-tree symlinks are invisible to those
// tools even when they point at a valid cache checkout.
//
// First turns (refresh=true) recopy from src. Later turns reuse an existing
// real directory. Leftover symlinks from older sessions are always replaced.
func materializeClarifyRepo(src, dest string, refresh bool) error {
	src = filepath.Clean(strings.TrimSpace(src))
	dest = filepath.Clean(strings.TrimSpace(dest))
	if src == "" || dest == "" {
		return fmt.Errorf("empty clarify repo path")
	}
	if src == dest {
		return fmt.Errorf("clarify repo source and destination are the same")
	}
	info, err := os.Lstat(dest)
	if err == nil {
		isLink := info.Mode()&os.ModeSymlink != 0
		if !isLink && info.IsDir() && !refresh {
			return nil
		}
		if err := os.RemoveAll(dest); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	return cloneClarifyTree(src, dest)
}

func cloneClarifyTree(src, dest string) error {
	srcInfo, err := os.Stat(src)
	if err != nil {
		return err
	}
	if !srcInfo.IsDir() {
		return fmt.Errorf("clarify repo source is not a directory: %s", src)
	}
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() && d.Name() == ".git" {
			return fs.SkipDir
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := dest
		if rel != "." {
			target = filepath.Join(dest, rel)
		}
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		if err := os.Link(path, target); err == nil {
			return nil
		}
		return copyClarifyFile(path, target)
	})
}

func copyClarifyFile(src, dest string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	mode := info.Mode().Perm()
	if mode == 0 {
		mode = 0o600
	}
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

type clarifyCommandOpts struct {
	Bin, Model, Prompt, RunID, SessionID string
	Resume                               bool
	Native                               bool
	MCPConfig, Settings                  string
	SubmitOnly                           bool
}

func prepareClarifyCommand(bin, model, prompt, runID, sessionID string, resume bool) (runtime.CommandSpec, error) {
	return prepareClarifyCommandWith(clarifyCommandOpts{Bin: bin, Model: model, Prompt: prompt, RunID: runID, SessionID: sessionID, Resume: resume, Native: true})
}

func prepareClarifyCommandWith(opts clarifyCommandOpts) (runtime.CommandSpec, error) {
	args := []string{"-p", "--max-turns", "500", "--output-format", "stream-json", "--include-partial-messages"}
	if strings.TrimSpace(opts.MCPConfig) != "" {
		args = append(args, "--mcp-config", opts.MCPConfig, "--strict-mcp-config")
		if strings.TrimSpace(opts.Settings) != "" {
			args = append(args, "--settings", opts.Settings)
		}
	}
	inv := runtime.InvocationOptions{RunID: opts.RunID, NodeID: "clarify"}
	if opts.Resume && strings.TrimSpace(opts.SessionID) != "" {
		inv.ResumeSessionID = opts.SessionID
	} else if strings.TrimSpace(opts.SessionID) != "" {
		args = append(args, "--session-id", opts.SessionID)
	}
	ex := domain.ExecutorDefinition{Kind: "codebuddy", Binary: opts.Bin, Model: opts.Model, Args: args}
	command, err := runtime.PrepareProviderCommand(ex, opts.Prompt, "local", inv)
	if err != nil {
		return runtime.CommandSpec{}, err
	}
	command.Argv = applyNativeToolSafety(command.Argv, AgentToolClarify)
	if opts.SubmitOnly {
		command.Argv = appendDisallowedTools(command.Argv, "Read,Grep,Glob")
	}
	if strings.TrimSpace(opts.MCPConfig) != "" {
		command = command.WithMCPStartupWait(agentToolSessionMCPStartupWait)
	}
	return runtime.PromptOnStdin(command, opts.Prompt), nil
}

func appendDisallowedTools(argv []string, extra string) []string {
	extra = strings.TrimSpace(extra)
	if extra == "" {
		return argv
	}
	for i, arg := range argv {
		if arg == "--disallowedTools" && i+1 < len(argv) {
			cur := strings.TrimSpace(argv[i+1])
			if cur == "" {
				argv[i+1] = extra
			} else {
				argv[i+1] = cur + "," + extra
			}
			return argv
		}
	}
	return append(argv, "--disallowedTools", extra)
}

func captureClarifySessionID(line string) string {
	var event map[string]any
	if json.Unmarshal([]byte(line), &event) != nil {
		return ""
	}
	sid, _ := event["session_id"].(string)
	return strings.TrimSpace(sid)
}

// clarifyResumeTurnPrompt re-anchors every resumed round on the original
// work item: long sessions otherwise drift toward whatever the latest answer
// or the code just read happened to mention.
func clarifyResumeTurnPrompt(title, message string, assistantRounds int) string {
	msg := strings.TrimSpace(message)
	if msg == "" {
		msg = "Continue clarification using information already available in the session."
	}
	var b strings.Builder
	b.WriteString("This is the user's clarification reply. Continue using the code, original issue, comments and conversation already read. Do not repeat previous questions or reread the same successfully fetched issue, comments or documents.")
	if title = strings.TrimSpace(title); title != "" {
		b.WriteString("\nScope anchor: clarify only the requirement \"" + title + "\" itself, following the original scope rules. If the user introduces other requests, do not pursue them; record them in the out-of-scope section of summary and suggest a separate requirement.")
	}
	b.WriteString(clarifyRoundBudgetHint(assistantRounds))
	b.WriteString("When finished, call submit_clarification.\nUser: ")
	b.WriteString(msg)
	return b.String()
}

// clarifyRoundBudgetHint nudges the model to conclude once several rounds
// have passed; without a stop condition it keeps finding "new" questions,
// and the only new ones left are about neighbouring features.
func clarifyRoundBudgetHint(assistantRounds int) string {
	if assistantRounds < 3 {
		return ""
	}
	return fmt.Sprintf("\nThere have been %d clarification rounds. Unless missing information still blocks starting work, conclude with ready=true; record reasonable assumptions based on existing code conventions in summary.", assistantRounds)
}

func clarifyNativeRetryPrompt() string {
	return "No valid clarification was submitted; this turn is not complete. Correct the tool validation errors and call submit_clarification again. ready=false requires specific questions, not just summary. Multiple-choice options need at least two distinct choices; for open-ended questions use freeText=true and options=[]. If nothing still blocks work, submit ready=true and summary."
}

func isClarifyProtocolObject(v any) bool {
	m, ok := v.(map[string]any)
	if !ok || m == nil {
		return false
	}
	if _, ok := m["summary"]; ok {
		return true
	}
	if _, ok := m["questions"]; ok {
		return true
	}
	if _, ok := m["ready"]; ok {
		return true
	}
	if _, ok := m["mcpCalls"]; ok {
		return true
	}
	return false
}

func classifyClarifyProtocolError(err error) string {
	if err == nil {
		return "ok"
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "未返回 JSON"):
		return "invalid_json"
	case strings.Contains(msg, "缺少 summary") || strings.Contains(msg, "The ready conclusion requires summary"):
		return "ready_missing_summary"
	case strings.Contains(msg, "既没有 questions"):
		return "empty_questions"
	case strings.Contains(msg, "问题文本为空") || strings.Contains(msg, "Question text is empty"):
		return "empty_question_text"
	default:
		return "invalid_schema"
	}
}

func clarifySystemPrompt(intro, mcpStep, focus string) string {
	return fmt.Sprintf("%s\n1. Read code in the current working directory using Read/Grep/Glob to locate the changes required by this work item and its existing implementation.\n%s\n3. Focus on %s. Use code, original issue/comments and conversation history to identify missing information that blocks starting the work.\n4. Call submit_clarification when finished. Only that call completes this turn.\n\nScope rules (most important):\n- The title and description under the requirement heading define the scope. Clarify only what is needed to complete this requirement, not the whole module or project.\n- Read code to locate changes and confirm existing behavior, not to find additional work. Do not ask about adjacent features, historical issues, optimizations or future extensions.\n- Do not ask questions or present options that expand scope, such as supporting X too, also changing Y or changing other pages. Mention relevant adjacent matters briefly in the out-of-scope section of summary only.\n- If a user answer introduces new requests outside this requirement, do not follow up on them. Record them as out of scope and suggest a separate requirement.\n- Do not ask questions for their own sake. Make reasonable assumptions based on existing code conventions and record them in summary. If no information blocks work, set ready=true.\n\nQuestions must be concrete and code-based:\n- Instead of asking what the scope is, ask whether the requested change X, handled by A in code, should modify A or introduce a new entry point. Questions must concern something already mentioned in the requirement.\n- Ask only the 1-3 most important new questions per turn in questions, not just listing gaps in summary.\n- ready=false requires questions. Multiple-choice options must contain at least two distinct actionable choices within scope. For paths, quantities or other open-ended input, use freeText=true, options=[] and multiSelect=false; do not invent choices.\n- When ready=true, organize summary into scope, out of scope, acceptance criteria and assumptions.\n- Correct tool validation errors and resubmit.\n- TAPD id, workspace_id and entry_id must be strings.\n- Briefly describe reading code or the original issue in the user's request language (English if unclear).\n", intro, mcpStep, focus)
}
