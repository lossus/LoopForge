package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"agentflow/internal/auth"
	"agentflow/internal/domain"
)

const (
	assistantProposalStart = "start"
	assistantProposalEnd   = "end"

	assistantProposalReasonMax = 500
)

// assistantProposal marks a draft Main Bot submits on its own to hand work to
// a LOOP. Roles never need one: Main Bot dispatches them directly.
type assistantProposal struct {
	Reason string `json:"reason"`
	// Timing is start when the whole request belongs to the LOOP and Main Bot
	// asks before doing the work, end when Main Bot finished its part and
	// offers follow-up work the turn does not depend on.
	Timing string `json:"timing"`
	// ExpiresAt is when an unanswered timing=start proposal hands the work
	// back to Main Bot. Host-stamped; model output never sets it.
	ExpiresAt *time.Time `json:"expiresAt,omitempty"`
}

func assistantProposalSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"reason", "timing"},
		"description":          "Proposal to use a LOOP: required when the user has not mentioned a LOOP with @ or explicitly requested a LOOP or complete workflow, and you decide to delegate through issues_save (with workflow binding), issues_dispatch or runs_start. Omit when the user explicitly requested it.",
		"properties": map[string]any{
			"reason": map[string]any{"type": "string", "description": "Explain in one sentence why using a LOOP is more appropriate for this task."},
			"timing": map[string]any{"type": "string", "enum": []string{assistantProposalStart, assistantProposalEnd}, "description": "start: delegate the whole task to a LOOP before starting it yourself; end: your own work is complete and this is optional follow-up work."},
		},
	}
}

// assistantSOPDraft reports whether a draft hands work to a LOOP: dispatching
// an issue, starting a run, or a new requirement bound to a LOOP, which is how
// the LOOP route starts when the requirement does not exist yet.
func assistantSOPDraft(d assistantDraft) bool {
	switch d.Tool {
	case "issues_dispatch", "runs_start":
		return true
	case "issues_save":
		var body struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(d.Body, &body)
		return strings.TrimSpace(body.ID) == "" && assistantProposalTarget(d) != ""
	default:
		return false
	}
}

func validateAssistantProposal(d *assistantDraft) error {
	if d.Proposal != nil && !assistantSOPDraft(*d) {
		d.Proposal = nil
	}
	if d.Proposal == nil {
		return nil
	}
	d.Proposal.Reason = truncateRunes(strings.TrimSpace(d.Proposal.Reason), assistantProposalReasonMax)
	d.Proposal.Timing = strings.TrimSpace(d.Proposal.Timing)
	if d.Proposal.Timing != assistantProposalStart && d.Proposal.Timing != assistantProposalEnd {
		return fmt.Errorf("proposal.timing must be start or end")
	}
	if d.Proposal.Reason == "" {
		return fmt.Errorf("proposal.reason is required; explain in one sentence why using a LOOP is more appropriate")
	}
	return nil
}

// assistantProposalTarget names what a proposal hands the work to: the issue
// whose LOOP it dispatches, or the LOOP it starts or binds.
func assistantProposalTarget(d assistantDraft) string {
	if d.Tool == "issues_dispatch" {
		return assistantPathValue(d.Path, "id")
	}
	var body struct {
		WorkflowID string `json:"workflowId"`
		SOPMode    string `json:"sopMode"`
	}
	_ = json.Unmarshal(d.Body, &body)
	// A requirement that opts out of LOOP drops its workflowId on save.
	if (domain.Issue{SOPMode: body.SOPMode}).WithoutSOP() {
		return ""
	}
	return strings.TrimSpace(body.WorkflowID)
}

// assistantProposalHistory is what the transcript says about earlier
// proposals: whether the user turned them off and in which message, which
// ones were declined, whether an optional add-on was ever declined, and
// whether the latest answered one was taken.
type assistantProposalHistory struct {
	Muted       bool
	MutedAt     int
	DeclinedEnd bool
	Accepted    bool
	Declined    map[string]string
}

func proposalHistory(messages []assistantMessage) assistantProposalHistory {
	out := assistantProposalHistory{MutedAt: -1, Declined: map[string]string{}}
	for i, message := range messages {
		if message.Role != "assistant" {
			continue
		}
		var reply struct {
			Drafts []assistantDraft `json:"drafts"`
		}
		if json.Unmarshal([]byte(message.Content), &reply) != nil {
			continue
		}
		for _, d := range reply.Drafts {
			if d.Proposal == nil {
				continue
			}
			switch d.Decision {
			case domain.AssistantProposalAccepted:
				out.Accepted = true
			case "":
				// 帮我批准 runs an approved proposal without anyone answering it.
				if d.Saved {
					out.Accepted = true
				}
			case domain.AssistantProposalMuted:
				out.Muted, out.MutedAt = true, i
				fallthrough
			case domain.AssistantProposalDeclined:
				out.Accepted = false
				out.Declined[assistantProposalTarget(d)] = assistantProposalLabel(d)
				out.DeclinedEnd = out.DeclinedEnd || d.Proposal.Timing == assistantProposalEnd
			case domain.AssistantProposalExpired:
				// Main Bot already took this one over; asking again would
				// block the conversation a second time.
				out.Accepted = false
				out.Declined[assistantProposalTarget(d)] = assistantProposalLabel(d)
			}
		}
	}
	return out
}

func assistantProposalLabel(d assistantDraft) string {
	if d.Tool == "issues_dispatch" {
		return "Dispatch requirement " + assistantProposalTarget(d) + " using its LOOP"
	}
	return "Start LOOP " + assistantProposalTarget(d)
}

// delegationContext tells Main Bot when to hand work to a role or a LOOP on
// its own, only for what the user turned on in the AI 助手 settings, and,
// whenever the project has LOOPs, that outside full access a LOOP it picks
// itself needs the user's or the reviewer's consent. Roles are always
// dispatched directly.
func delegationContext(req *assistantRequest, prefs domain.AssistantPreferences, mode string, hasSOP bool) string {
	if strings.TrimSpace(req.ProjectID) == "" {
		return ""
	}
	var b strings.Builder
	if prefs.ProactiveRoles || prefs.ProactiveSOPs {
		b.WriteString(assistantDelegationHeading)
		b.WriteString(assistantDelegationSelf)
		b.WriteString(assistantDelegationSkill)
		if prefs.ProactiveRoles {
			b.WriteString(assistantDelegationRole)
			b.WriteString(assistantDelegationRoleCheck)
		}
		if prefs.ProactiveSOPs {
			b.WriteString(assistantDelegationSOP)
			if mode == AssistantApprovalAuto {
				b.WriteString(assistantDelegationSOPAuto)
			}
		}
	}
	if mode == AssistantApprovalAuto || !hasSOP {
		return b.String()
	}
	if mode == AssistantApprovalAssisted {
		b.WriteString("## Approval for LOOP delegation\n")
		b.WriteString("Assisted approval mode: when you decide to use a LOOP, call the write tool directly (issues_save with a LOOP binding for a new requirement, issues_dispatch for an existing one). An independent AI reviewer decides whether the LOOP is appropriate and directly allows or denies it. Do not submit a draft card. If denied, adapt to the reason or handle the task yourself.\n")
		return b.String()
	}
	b.WriteString("## Obtain consent before delegating to a LOOP\n")
	b.WriteString(assistantProposalRules)
	history := proposalHistory(req.Messages)
	if history.Muted {
		b.WriteString("The user disabled LOOP suggestions in this conversation. Do not submit any more drafts containing proposal. Complete the user's request yourself.\n")
	} else if len(history.Declined) > 0 {
		labels := make([]string, 0, len(history.Declined))
		for _, label := range history.Declined {
			labels = append(labels, label)
		}
		b.WriteString("The user previously rejected these suggestions in this conversation; do not suggest them again: " + strings.Join(labels, "、") + "。\n")
		if history.DeclinedEnd {
			b.WriteString("The user rejected timing=end follow-up proposals in this conversation. Do not suggest any more timing=end proposals.\n")
		}
	}
	return b.String()
}

// assistantInstructionsContext carries the user's own rules for Main Bot.
func assistantInstructionsContext(prefs domain.AssistantPreferences) string {
	text := strings.TrimSpace(prefs.Instructions)
	if text == "" {
		return ""
	}
	return "## User's custom instructions\nThe following rules come from the user's AI Assistant settings. Follow them within the platform rules and approval mode:\n" + text + "\n"
}

const (
	assistantDelegationHeading   = "## Work directly, use a skill, or delegate to a role or LOOP\n"
	assistantDelegationSelf      = "- Work directly by default: questions, explanations, read-only queries, small changes and tasks the user asks you to do yourself or change directly.\n"
	assistantDelegationSkill     = "- Skills: if a task matches a skill description, load it with the Skill tool and follow its instructions. Loading a skill does not require user confirmation.\n"
	assistantDelegationRole      = "- Delegate to a role when the whole task matches its responsibility (such as independent review or a full test suite) and is substantial; when your code changes affect high-risk areas such as money/credits, concurrency, authentication/authorization, migrations or external interfaces and need independent review or testing; or when independent work can run in parallel. In these cases use the Agent tool to dispatch to an appropriate sub-agent without asking for consent. First tell the user in one sentence which role will handle it and why.\n"
	assistantDelegationRoleCheck = "- Final check: before replying, if you changed the high-risk code described above and the project has review or test roles, dispatch an independent review using the Agent tool (specify repository, changed files and review focus in prompt). Check its conclusions and report them with your own results. Otherwise reply normally.\n"
	assistantDelegationSOP       = "- Use a LOOP when the user requests a new repository requirement or feature (not a bug fix or minor change) and the project has a matching LOOP. Requests to advance, deliver or implement such a requirement fall into this category. Delegate before implementing rather than finishing the work yourself first.\n"
	assistantDelegationSOPAuto   = "Full-access mode: use the write tools directly for LOOP delegation (issues_save with workflow binding for a new requirement, issues_dispatch for an existing one). Explain which LOOP was selected and why in your reply.\n"

	assistantProposalRules = "When the user has not mentioned a LOOP with @ or explicitly requested a LOOP or full workflow, your own decision to delegate is a proposal. Submit a draft with proposal={reason, timing}. For a new requirement, use issues_save with workflowId in body; the card itself is the proposal. For an existing requirement, submit issues_dispatch. After the user accepts, subsequent dispatch is explicitly requested and needs no proposal.\n- Asking to advance, deliver or implement a requirement does not by itself name a LOOP.\n- timing=start: the entire task belongs in a LOOP rather than being performed directly. Make only the few read-only queries needed for that decision, then submit immediately. Do not do half the work first. The card displays its confirmation deadline; do not mention it in message.\n- timing=end: complete your own work first and report it in message. Then submit an optional follow-up LOOP proposal. The user declining it must not affect the current delivery.\n- Do not submit a proposal midway through the task. At most one per turn. Do not propose for questions, read-only queries or minor changes.\n- If a timing=start proposal is rejected, perform the task yourself in the next turn.\n"
)

// vetProposalDrafts makes Main Bot ask before a LOOP the user did not ask
// for, outside full access, and rejects proposals the conversation no longer
// accepts, before submit_assistant_reply ends the turn.
func (h *assistantHandlers) vetProposalDrafts(session *AgentToolSession, reply *assistantReply) error {
	if session.ExecMode.AutoWrite {
		return nil
	}
	var messages []assistantMessage
	var history *assistantProposalHistory
	load := func() *assistantProposalHistory {
		if history == nil {
			// Prefer the request. A new personal session is stored after the
			// reply, so a LOOP the user just named is only here.
			messages = append([]assistantMessage(nil), session.turnMessages...)
			if len(messages) == 0 {
				if conv, ok := h.repo.AssistantSession(session.ChatOwnerID, session.ChatSessionID); ok {
					messages = conv.Messages
				}
			}
			loaded := proposalHistory(messages)
			history = &loaded
		}
		return history
	}
	for i := range reply.Drafts {
		d := &reply.Drafts[i]
		if !assistantSOPDraft(*d) {
			continue
		}
		if d.Proposal == nil {
			// Only what the user said after turning proposals off counts.
			if h.sopRequested(session.ProjectID, messages[load().MutedAt+1:]) {
				continue
			}
			if history.Muted {
				return errors.New("用户已关闭本会话的 LOOP 建议，之后也没点名要走 LOOP：自己完成用户的请求")
			}
			if history.Accepted {
				continue
			}
			return fmt.Errorf("用户没有 @ LOOP 也没点名要走 LOOP，%s 这张卡是你的建议：给它带上 proposal={reason, timing:\"start\"}，用户可以选择让你自己做", d.Tool)
		}
		load()
		if history.Muted {
			return errors.New("用户已关闭本会话的 LOOP 建议：自己完成用户的请求；如果用户本轮明确要求走 LOOP，请他用 @LOOP 发起")
		}
		if _, declined := history.Declined[assistantProposalTarget(*d)]; declined {
			return errors.New("用户在本会话已拒绝过这条建议，不要再提：自己完成，或换一种做法")
		}
		if history.DeclinedEnd && d.Proposal.Timing == assistantProposalEnd {
			return errors.New("用户在本会话拒绝过后续建议，不要再提 timing=end 建议：把草稿去掉，直接回复本轮结果")
		}
	}
	return nil
}

var assistantLOOPMention = regexp.MustCompile(`\bLOOP\b|(?:走|跑|运行|执行|触发|启动|派发)\s*(?i:loop)\b`)

// sopRequested also understands the legacy term in saved and new conversations.
// Match the branded term without confusing LoopForge or a programming loop with it.
func (h *assistantHandlers) sopRequested(projectID string, messages []assistantMessage) bool {
	names := []string{"sop", "完整流程", "走流程"}
	for _, wf := range h.repo.Workflows() {
		if wf.ProjectID == projectID {
			names = append(names, strings.ToLower(wf.ID), strings.ToLower(wf.Name))
		}
	}
	for _, m := range messages {
		if m.Role != "user" || m.Trigger != "" {
			continue
		}
		for _, ref := range m.References {
			if ref.Type == "sop" {
				return true
			}
		}
		for _, match := range assistantLOOPMention.FindAllStringIndex(m.Content, -1) {
			if !assistantMentionNegated(m.Content[:match[0]]) {
				return true
			}
		}
		text := strings.ToLower(m.Content)
		for _, name := range names {
			if name != "" && assistantMentionsUnnegated(text, name) {
				return true
			}
		}
	}
	return false
}

// assistantNegationWindow is how many runes before a mention are checked
// for a negation, so "不要走 LOOP" does not count as asking for one.
const assistantNegationWindow = 6

func assistantMentionsUnnegated(text, name string) bool {
	for from := 0; ; {
		at := strings.Index(text[from:], name)
		if at < 0 {
			return false
		}
		at += from
		if !assistantMentionNegated(text[:at]) {
			return true
		}
		from = at + len(name)
	}
}

func assistantMentionNegated(before string) bool {
	runes := []rune(before)
	if len(runes) > assistantNegationWindow {
		before = string(runes[len(runes)-assistantNegationWindow:])
	}
	return strings.ContainsAny(before, "不别勿免") || strings.Contains(before, "无需") || strings.Contains(before, "没必要")
}

type assistantProposalFollowUp struct {
	Text string `json:"text"`
}

// decideProposal records the user's answer to a proposal card. The card
// accepts before it runs its operation, so a timeout that already handed the
// work to Main Bot makes the accept fail instead of doing it twice; declining
// a timing=start proposal returns the turn the client sends next.
func (h *assistantHandlers) decideProposal(c *gin.Context) {
	user, ok := h.requestUser(c.Request, true)
	if !ok {
		c.JSON(401, gin.H{"error": "请先登录"})
		return
	}
	id := strings.TrimSpace(c.Param("id"))
	ownerID, shared, err := h.conversationScope(c, id, "", "", user.ID)
	if err != nil {
		c.JSON(403, gin.H{"error": err.Error()})
		return
	}
	var body struct {
		MessageIndex int    `json:"messageIndex"`
		DraftIndex   int    `json:"draftIndex"`
		Decision     string `json:"decision"`
	}
	if !decode(c, &body) {
		return
	}
	switch body.Decision {
	case domain.AssistantProposalAccepted, domain.AssistantProposalDeclined, domain.AssistantProposalMuted:
	default:
		c.JSON(400, gin.H{"error": "未知的处理方式"})
		return
	}
	if job, ok := h.readGeneration(ownerID, id); ok && job.Status == "running" {
		c.JSON(409, gin.H{"error": "请等待回复结束后再处理建议"})
		return
	}
	existing, err := loadAssistantConversation(h.repo, ownerID, id)
	if err != nil {
		c.JSON(404, gin.H{"error": "对话不存在"})
		return
	}
	if body.MessageIndex < 0 || body.MessageIndex >= len(existing.Messages) || existing.Messages[body.MessageIndex].Role != "assistant" {
		c.JSON(400, gin.H{"error": "建议不存在"})
		return
	}
	var content map[string]any
	if json.Unmarshal([]byte(existing.Messages[body.MessageIndex].Content), &content) != nil {
		c.JSON(400, gin.H{"error": "建议不存在"})
		return
	}
	drafts, _ := content["drafts"].([]any)
	if body.DraftIndex < 0 || body.DraftIndex >= len(drafts) {
		c.JSON(400, gin.H{"error": "建议不存在"})
		return
	}
	raw, _ := drafts[body.DraftIndex].(map[string]any)
	encoded, _ := json.Marshal(raw)
	var draft assistantDraft
	if raw == nil || json.Unmarshal(encoded, &draft) != nil || draft.Proposal == nil {
		c.JSON(400, gin.H{"error": "这不是派发建议"})
		return
	}
	if draft.Decision != "" {
		c.JSON(409, gin.H{"error": "这条建议已经处理过"})
		return
	}
	raw["decision"] = body.Decision
	next := existing
	next.Messages = append([]assistantMessage(nil), existing.Messages...)
	next.Messages[body.MessageIndex].Content = jsonObject(content)
	// Recording a decision never renames; keep a title saved since the read.
	next.TitleEdited = false
	var saveErr error
	if shared {
		saveErr = h.repo.PutSharedAssistantReceipt(ownerID, next, existing)
	} else {
		saveErr = h.repo.PutAssistantSessionIfUnchanged(ownerID, next, existing)
	}
	if saveErr != nil {
		c.JSON(409, gin.H{"error": "会话已更新，请刷新后再处理"})
		return
	}
	stored, err := loadAssistantConversation(h.repo, ownerID, id)
	if err != nil {
		c.JSON(500, gin.H{"error": "保存对话失败"})
		return
	}
	var followUp *assistantProposalFollowUp
	if body.Decision != domain.AssistantProposalAccepted && draft.Proposal.Timing == assistantProposalStart {
		followUp = &assistantProposalFollowUp{Text: assistantProposalDeclinedText}
	}
	c.JSON(200, gin.H{"session": sanitizeAssistantSessionForViewer(stored, user.ID), "followUp": followUp})
}

const assistantProposalDeclinedText = "不走 LOOP，这件事由你直接完成。"

// assistantProposalTimeout is how long a timing=start proposal blocks the
// conversation before Main Bot does the work itself.
const assistantProposalTimeout = 3 * time.Minute

const (
	assistantProposalExpiredText    = "LOOP 建议超时未确认，这件事由你直接完成。"
	assistantProposalTimeoutTrigger = "proposal_timeout"
)

// stampProposalDeadlines gives each pending timing=start proposal the
// deadline its card counts down to; a zero deadline means no timer will run.
func stampProposalDeadlines(drafts []assistantDraft, deadline time.Time) {
	for i, d := range drafts {
		if d.Proposal == nil {
			continue
		}
		p := *d.Proposal
		p.ExpiresAt = nil
		if !deadline.IsZero() && p.Timing == assistantProposalStart && d.Decision == "" && !d.Saved {
			at := deadline.UTC()
			p.ExpiresAt = &at
		}
		drafts[i].Proposal = &p
	}
}

// pendingStartProposal finds the timing=start proposal the latest reply is
// still waiting on.
func pendingStartProposal(messages []assistantMessage) (messageIndex, draftIndex int, deadline time.Time, ok bool) {
	last := len(messages) - 1
	if last < 0 || messages[last].Role != "assistant" {
		return 0, 0, time.Time{}, false
	}
	var reply struct {
		Drafts []assistantDraft `json:"drafts"`
	}
	if json.Unmarshal([]byte(messages[last].Content), &reply) != nil {
		return 0, 0, time.Time{}, false
	}
	for i, d := range reply.Drafts {
		if d.Proposal != nil && d.Proposal.Timing == assistantProposalStart && d.Proposal.ExpiresAt != nil && d.Decision == "" && !d.Saved {
			return last, i, *d.Proposal.ExpiresAt, true
		}
	}
	return 0, 0, time.Time{}, false
}

// expireProposalLater hands an unanswered timing=start proposal back to Main
// Bot at its deadline, so a task left alone does not stall on
// a card. Anything the user does first — answering it, sending a message,
// starting another turn — leaves the conversation as it is.
func (h *assistantHandlers) expireProposalLater(parent context.Context, g domain.AssistantGeneration, req assistantRequest, actor *auth.User) {
	session, ok := h.repo.AssistantSession(g.UserID, g.SessionID)
	if !ok {
		return
	}
	messageIndex, draftIndex, deadline, ok := pendingStartProposal(session.Messages)
	if !ok {
		return
	}
	time.AfterFunc(time.Until(deadline), func() {
		done := inflightTasks.Add()
		defer done()
		steer := h.expireProposal(g.UserID, g.SessionID, messageIndex, draftIndex, deadline, g.ActorID, g.ActorName)
		if steer == nil {
			return
		}
		steer.Model, steer.Effort, steer.ApprovalMode = req.Model, req.Effort, req.ApprovalMode
		h.followSteer(parent, g, steer, actor)
	})
}

// expireProposal marks the proposal expired and appends the turn that tells
// Main Bot to do the work, or returns nil when the conversation moved on —
// including a regenerated reply whose card is not the one timed.
func (h *assistantHandlers) expireProposal(ownerID int64, sessionID string, messageIndex, draftIndex int, deadline time.Time, actorID int64, actorName string) *domain.AssistantSteer {
	session, ok := h.repo.AssistantSession(ownerID, sessionID)
	if !ok || len(session.Messages) != messageIndex+1 {
		return nil
	}
	var content map[string]any
	if json.Unmarshal([]byte(session.Messages[messageIndex].Content), &content) != nil {
		return nil
	}
	drafts, _ := content["drafts"].([]any)
	if draftIndex < 0 || draftIndex >= len(drafts) {
		return nil
	}
	raw, _ := drafts[draftIndex].(map[string]any)
	if decision, _ := raw["decision"].(string); raw == nil || decision != "" || raw["saved"] == true {
		return nil
	}
	proposal, _ := raw["proposal"].(map[string]any)
	timing, _ := proposal["timing"].(string)
	stamped, _ := proposal["expiresAt"].(string)
	if at, err := time.Parse(time.RFC3339Nano, stamped); timing != assistantProposalStart || err != nil || !at.Equal(deadline) {
		return nil
	}
	raw["decision"] = domain.AssistantProposalExpired
	steer := &domain.AssistantSteer{Content: assistantProposalExpiredText, ActorID: actorID, ActorName: actorName, Trigger: assistantProposalTimeoutTrigger}
	next := session
	next.Messages = append([]assistantMessage(nil), session.Messages...)
	next.Messages[messageIndex].Content = jsonObject(content)
	next.Messages = append(next.Messages, assistantMessage{Role: "user", Content: steer.Content, AuthorID: actorID, AuthorName: actorName, CreatedAt: time.Now().UTC(), Trigger: steer.Trigger})
	if err := h.repo.PutAssistantSessionIfUnchanged(ownerID, next, session); err != nil {
		return nil
	}
	return steer
}
