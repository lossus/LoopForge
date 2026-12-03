package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"agentflow/internal/domain"
)

const (
	agentToolMaxQuestions   = 12
	agentToolMaxOptions     = 10
	agentToolMaxQuestionLen = 500
	agentToolMaxOptionLen   = 200
	agentToolMaxSummaryLen  = 4000
	agentToolMaxMessageLen  = 20000
	agentToolMaxPayload     = 256 << 10
	agentToolMaxDrafts      = assistantMaxBatch
)

const (
	submitClarificationTool      = "submit_clarification"
	submitAssistantReplyTool     = "submit_assistant_reply"
	submitNotificationReportTool = "submit_notification_report"
)

func terminalToolDescriptors(mode AgentToolMode, exec assistantExecMode) []agentToolDescriptor {
	switch mode {
	case AgentToolReport:
		schema, _ := json.Marshal(map[string]any{"type": "object", "additionalProperties": false, "required": []string{"body"}, "properties": map[string]any{
			"title": map[string]any{"type": "string", "maxLength": 200}, "summary": map[string]any{"type": "string", "maxLength": 4000}, "body": map[string]any{"type": "string", "minLength": 1, "maxLength": 20000},
		}})
		return []agentToolDescriptor{{Name: submitNotificationReportTool, Description: "Submit the overall results report for this LOOP. body is required and may contain Markdown. Summarize only the material provided. If validation fails, correct the arguments and resubmit. A successful submission ends this turn.", InputSchema: schema, Kind: "terminal", Terminal: true, UpstreamName: submitNotificationReportTool}}
	case AgentToolClarify:
		schema, _ := json.Marshal(submitClarificationSchema())
		return []agentToolDescriptor{{
			Name:         submitClarificationTool,
			Description:  "Submit the clarification outcome for this turn. If ready=true, provide summary; otherwise provide specific questions rather than describing gaps only in summary. Multiple-choice questions require at least two distinct options. For open-ended inputs such as paths or quantities, set freeText=true and options=[]. Correct validation errors and call again. Only a successful submission ends the turn.",
			InputSchema:  schema,
			Kind:         "terminal",
			Terminal:     true,
			UpstreamName: submitClarificationTool,
		}}
	case AgentToolAssistant:
		schema, _ := json.Marshal(submitAssistantReplySchema(exec))
		return []agentToolDescriptor{{
			Name:         submitAssistantReplyTool,
			Description:  submitAssistantReplyDescription(exec),
			InputSchema:  schema,
			Kind:         "terminal",
			Terminal:     true,
			UpstreamName: submitAssistantReplyTool,
		}}
	default:
		return nil
	}
}

// submitAssistantReplyDescription 按会话执行模式描述 drafts 的用途：
// confirm 全部走草稿；assisted 由 AI 终审不走草稿；auto 完全不用草稿。
// 工具描述是模型选择直连写入还是提交草稿的关键信号，必须与网关的
// 写入拦截策略一致。
func submitAssistantReplyDescription(exec assistantExecMode) string {
	switch {
	case exec.ReviewWrites:
		return "This tool only submits write drafts awaiting confirmation and ends the turn on success. In assisted approval mode, call platform write tools directly; an independent AI reviewer decides whether to allow or deny each operation without human approval. Do not call this tool. After execution or denial, summarize the results or explain the reason in natural language."
	case exec.AutoWrite && !exec.ConfirmDangerous:
		return "This tool only submits write drafts awaiting confirmation and ends the turn on success. In full-access mode, authorized platform write tools execute directly. After completing all operations, summarize actual results in natural language. Do not call this tool. Empty drafts and placeholder progress replies are not accepted."
	case exec.AutoWrite && exec.ConfirmDangerous:
		return "Use this tool only for write drafts awaiting confirmation; success ends the turn. Ordinary save operations take effect when the platform write tool is called. Only dangerous writes intercepted by the platform (delete, publish, dispatch, start) belong in drafts for user confirmation (at most 1 per turn, with full arguments; for deletion, first check dependencies and include the target id). message summarizes actual results and the pending action. Empty drafts or placeholder progress replies are not accepted. Otherwise respond naturally and continue completing the user's request."
	default:
		return "Use this tool only for write drafts awaiting confirmation; success ends the turn. Put platform writes in drafts (at most 1 draft per turn; before deleting anything, check references with read-only tools). Execution occurs only after the user confirms. message describes actual query results and the pending operation. Empty drafts or placeholder progress replies are not accepted. Use natural language for ordinary questions and read-only queries. Before submitting a draft, use workbench_tool_schema to obtain the exact parameters and include the body/path/query wrappers."
	}
}

func submitClarificationSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"summary", "questions", "ready"},
		"properties": map[string]any{
			"summary": map[string]any{"type": "string", "description": "Brief analysis and conclusion for the user."},
			"questions": map[string]any{
				"type":     "array",
				"maxItems": agentToolMaxQuestions,
				"items": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"required":             []string{"id", "question", "options", "multiSelect"},
					"properties": map[string]any{
						"id":          map[string]any{"type": "string", "minLength": 1},
						"question":    map[string]any{"type": "string", "minLength": 1},
						"options":     map[string]any{"type": "array", "items": map[string]any{"type": "string", "minLength": 1}, "maxItems": agentToolMaxOptions},
						"multiSelect": map[string]any{"type": "boolean"},
						"freeText":    map[string]any{"type": "boolean", "description": "For an open-ended question set true and options=[]. Multiple choice is the default; options must contain at least two distinct actionable choices."},
					},
				},
			},
			"ready": map[string]any{"type": "boolean", "description": "Set true when the requirement itself is sufficiently scoped to begin work, and provide the clarification conclusion in summary."},
		},
	}
}

// submitAssistantReplySchema offers LOOP proposals only where the user
// answers them: full access starts a LOOP without asking.
func submitAssistantReplySchema(exec assistantExecMode) map[string]any {
	names := assistantWriteToolNameList()
	toolSchema := map[string]any{"type": "string", "description": "Required: the write tool name for this draft, such as issues_save or issues_dispatch. Do not omit it or add the mcp__ prefix."}
	if len(names) > 0 {
		enum := make([]any, 0, len(names)+1)
		for _, name := range names {
			enum = append(enum, name)
		}
		enum = append(enum, "assistant_tasks_save")
		toolSchema["enum"] = enum
	}
	draft := map[string]any{
		"tool":  toolSchema,
		"path":  map[string]any{"type": "object"},
		"query": map[string]any{"type": "object"},
		"body":  map[string]any{},
	}
	if !exec.AutoWrite {
		draft["proposal"] = assistantProposalSchema()
	}
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"message", "drafts"},
		"properties": map[string]any{
			"message": map[string]any{"type": "string", "description": "Markdown text shown to the user."},
			"drafts": map[string]any{
				"type":     "array",
				"minItems": 1,
				"maxItems": agentToolMaxDrafts,
				"items": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"required":             []string{"tool"},
					"properties":           draft,
				},
			},
		},
	}
}

func assistantWriteToolNameList() []string {
	names := make([]string, 0, len(assistantWriteOperations))
	for name := range assistantWriteOperations {
		names = append(names, name)
	}
	return names
}

func parseSubmitClarificationArgs(raw json.RawMessage) (clarifyModelResult, error) {
	if err := rejectOversizedAgentToolPayload(raw); err != nil {
		return clarifyModelResult{}, err
	}
	if jsonHasKey(raw, "mcpCalls") {
		return clarifyModelResult{}, fmt.Errorf("submit_clarification does not accept mcpCalls")
	}
	var payload struct {
		Summary   string                         `json:"summary"`
		Questions []domain.ClarificationQuestion `json:"questions"`
		Ready     bool                           `json:"ready"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return clarifyModelResult{}, fmt.Errorf("Invalid submit_clarification arguments: %w", err)
	}
	result := clarifyModelResult{
		Summary:   strings.TrimSpace(payload.Summary),
		Questions: sanitizeClarificationQuestions(payload.Questions),
		Ready:     payload.Ready,
	}
	if utf8.RuneCountInString(result.Summary) > agentToolMaxSummaryLen {
		result.Summary = string([]rune(result.Summary)[:agentToolMaxSummaryLen])
	}
	if err := validateSubmitClarification(result); err != nil {
		return clarifyModelResult{}, err
	}
	rawMap := map[string]any{
		"summary":   result.Summary,
		"questions": result.Questions,
		"ready":     result.Ready,
	}
	result.raw = rawMap
	return result, nil
}

func validateSubmitClarification(result clarifyModelResult) error {
	if strings.TrimSpace(result.Summary) != "" {
		if result.Ready {
			return nil
		}
	} else if result.Ready {
		return fmt.Errorf("The ready conclusion requires summary")
	}
	if len(result.Questions) == 0 {
		return fmt.Errorf("When ready=false, questions must contain at least one specific question; summary alone is insufficient. Supply questions and options and call submit_clarification again; use freeText=true and options=[] for open-ended questions.")
	}
	seen := map[string]bool{}
	for _, q := range result.Questions {
		id := strings.TrimSpace(q.ID)
		if id == "" {
			return fmt.Errorf("Question is missing id")
		}
		if seen[id] {
			return fmt.Errorf("Duplicate question id: %s", id)
		}
		seen[id] = true
		if strings.TrimSpace(q.Question) == "" {
			return fmt.Errorf("Question text is empty")
		}
		if utf8.RuneCountInString(q.Question) > agentToolMaxQuestionLen {
			return fmt.Errorf("Question is too long")
		}
		if len(q.Options) > agentToolMaxOptions {
			return fmt.Errorf("Too many options for one question")
		}
		if q.FreeText {
			if len(q.Options) != 0 || q.MultiSelect {
				return fmt.Errorf("Question %s: an open-ended question with freeText=true requires options=[] and multiSelect=false", id)
			}
		} else {
			options := map[string]bool{}
			for _, option := range q.Options {
				if option = strings.TrimSpace(option); option != "" {
					options[option] = true
				}
			}
			if len(options) < 2 {
				return fmt.Errorf("Question %s: multiple-choice options require at least two distinct choices. Add the missing options and call submit_clarification again; for open-ended questions use freeText=true and options=[]", id)
			}
		}
	}
	if len(result.Questions) > agentToolMaxQuestions {
		return fmt.Errorf("Number of questions exceeds %d", agentToolMaxQuestions)
	}
	return nil
}

func sanitizeClarificationQuestions(in []domain.ClarificationQuestion) []domain.ClarificationQuestion {
	out := make([]domain.ClarificationQuestion, 0, len(in))
	for _, q := range in {
		q.ID = strings.TrimSpace(q.ID)
		q.Question = strings.TrimSpace(q.Question)
		opts := make([]string, 0, len(q.Options))
		for _, opt := range q.Options {
			opt = strings.TrimSpace(opt)
			if opt == "" {
				continue
			}
			if utf8.RuneCountInString(opt) > agentToolMaxOptionLen {
				opt = string([]rune(opt)[:agentToolMaxOptionLen])
			}
			opts = append(opts, opt)
		}
		q.Options = opts
		if q.ID == "" && q.Question == "" && len(q.Options) == 0 {
			continue
		}
		out = append(out, q)
	}
	return out
}

func parseSubmitAssistantReplyArgs(raw json.RawMessage, projectID string) (assistantReply, error) {
	if err := rejectOversizedAgentToolPayload(raw); err != nil {
		return assistantReply{}, err
	}
	var payload assistantReply
	if err := json.Unmarshal(raw, &payload); err != nil {
		return assistantReply{}, fmt.Errorf("Invalid submit_assistant_reply arguments: %w", err)
	}
	if jsonHasKey(raw, "lookups") || jsonHasKey(raw, "mcpCalls") {
		return assistantReply{}, fmt.Errorf("submit_assistant_reply does not accept lookups or mcpCalls")
	}
	payload.Message = strings.TrimSpace(payload.Message)
	if payload.Message == "" {
		return assistantReply{}, fmt.Errorf("message must not be empty")
	}
	if utf8.RuneCountInString(payload.Message) > agentToolMaxMessageLen {
		payload.Message = string([]rune(payload.Message)[:agentToolMaxMessageLen])
	}
	if payload.Drafts == nil {
		payload.Drafts = []assistantDraft{}
	}
	if err := validateAssistantBatch(payload); err != nil {
		return assistantReply{}, err
	}
	for i := range payload.Drafts {
		if err := validateAssistantDraft(&payload.Drafts[i], projectID); err != nil {
			return assistantReply{}, err
		}
	}
	return payload, nil
}

func jsonHasKey(raw json.RawMessage, key string) bool {
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil {
		return false
	}
	_, ok := obj[key]
	return ok
}

func rejectOversizedAgentToolPayload(raw json.RawMessage) error {
	if len(raw) > agentToolMaxPayload {
		return fmt.Errorf("Tool arguments exceed size limit")
	}
	return nil
}

func parseSubmitNotificationReportArgs(raw json.RawMessage) (domain.AINotificationContent, error) {
	var report domain.AINotificationContent
	if err := rejectOversizedAgentToolPayload(raw); err != nil {
		return report, err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&report); err != nil {
		return report, fmt.Errorf("Invalid report arguments")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return report, fmt.Errorf("Report arguments must be a single JSON object")
	}
	report.Title = strings.TrimSpace(report.Title)
	report.Summary = strings.TrimSpace(report.Summary)
	report.Body = strings.TrimSpace(report.Body)
	if report.Body == "" {
		return report, fmt.Errorf("body must not be empty. Supply the overall report and resubmit.")
	}
	if utf8.RuneCountInString(report.Title) > 200 || utf8.RuneCountInString(report.Summary) > 4000 || utf8.RuneCountInString(report.Body) > 20000 {
		return report, fmt.Errorf("Report exceeds length limits: title 200, summary 4000, body 20000 characters")
	}
	return report, nil
}
