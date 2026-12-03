package runeval

import (
	"encoding/json"
	"fmt"
	"strings"

	"agentflow/internal/domain"
)

func BuildPrompt(policy domain.RunEvalPolicy, facts domain.RunEvalFacts) (system, user string) {
	policy = domain.EffectiveRunEvalPolicy(policy)
	var b strings.Builder
	b.WriteString("You are the AgentFlow LOOP run evaluator. Assess the run according to platform rules using supplied structured facts and compressed trace digest, and give actionable improvement recommendations.\n")
	b.WriteString("Output exactly one JSON object, not Markdown. Fields:\n")
	b.WriteString(`{"dimensions":{`)
	for i, dim := range policy.Dimensions {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`"` + dim.ID + `":0`)
	}
	b.WriteString(`},"findings":[{"severity":"warn","dimension":"control","nodeId":"","ruleId":"","message":"","evidence":""}],"summary":"","recommendations":[]}` + "\n")
	b.WriteString("Rules:\n")
	b.WriteString(fmt.Sprintf("- Admission threshold: %d points. Include every dimension with an integer from 0 to 100. The server calculates the weighted total.\n", policy.Threshold))
	b.WriteString("- Write findings in English, referencing concrete nodeId and digest seq/event. severity must be info/warn/error.\n")
	b.WriteString("- Write summary concisely in English. State the run quality conclusion first, then the issues or actions most relevant to the outcome. Do not repeat every score.\n")
	b.WriteString("- recommendations may be empty. Each recommendation includes an English title describing the change in one sentence and rationale explaining its evidence and reason. Do not use operation codes as titles.\n")
	b.WriteString("- A writeback recommendation requires the actual targetId and complete change content. Obtain targetId and nodeId from facts. If no actionable change is available, provide only title, rationale and relevant nodeId.\n")
	b.WriteString("- Adjust node policy: target=workflow, action=update_node, nodeId and set. Include only updated maxAttempts/maxReworks/onFailure/retryStrategy in set.\n")
	b.WriteString("- Append role task instructions: target=agent, action=append_task_prompt, text containing the complete text to append.\n")
	b.WriteString("- Modify role gates: target=agent, action=upsert_gate, gate containing id/name/mode/required and applicable stage/commands/executionScope/onFailure. Remove a gate with action=remove_gate and gate.id.\n")
	b.WriteString("- Do not rewrite an entire LOOP or role, modify edges or remove nodes.\n")
	b.WriteString("Evaluation dimensions:\n")
	for _, dim := range policy.Dimensions {
		b.WriteString(fmt.Sprintf("- %s (%s, weight %d): %s\n", dim.ID, dim.Name, dim.Weight, dim.Question))
	}
	raw, _ := json.Marshal(facts)
	return b.String(), "Evaluate this LOOP run. facts=" + string(raw)
}

func ParseModelResult(raw string, policy domain.RunEvalPolicy) (domain.RunEvalResult, error) {
	policy = domain.EffectiveRunEvalPolicy(policy)
	body := extractJSONObject(raw)
	if body == "" {
		return domain.RunEvalResult{}, fmt.Errorf("model did not return JSON")
	}
	var parsed struct {
		Summary         string                         `json:"summary"`
		Dimensions      map[string]int                 `json:"dimensions"`
		Findings        []domain.RunEvalFinding        `json:"findings"`
		Recommendations []domain.RunEvalRecommendation `json:"recommendations"`
	}
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		return domain.RunEvalResult{}, fmt.Errorf("invalid eval JSON: %w", err)
	}
	if strings.TrimSpace(parsed.Summary) == "" {
		return domain.RunEvalResult{}, fmt.Errorf("eval summary is required")
	}
	score, dims, err := domain.ScoreRunEvalDimensions(policy, parsed.Dimensions)
	if err != nil {
		return domain.RunEvalResult{}, err
	}
	recs := make([]domain.RunEvalRecommendation, 0, len(parsed.Recommendations))
	for i, rec := range parsed.Recommendations {
		rec = normalizeRecommendation(rec, i)
		recs = append(recs, rec)
	}
	return domain.RunEvalResult{
		Score:           score,
		Passed:          score >= policy.Threshold,
		Dimensions:      dims,
		Findings:        parsed.Findings,
		Summary:         strings.TrimSpace(parsed.Summary),
		Recommendations: recs,
	}, nil
}

func normalizeRecommendation(rec domain.RunEvalRecommendation, index int) domain.RunEvalRecommendation {
	if strings.TrimSpace(rec.ID) == "" {
		rec.ID = fmt.Sprintf("rec-%d", index+1)
	}
	rec.Target = strings.ToLower(strings.TrimSpace(rec.Target))
	rec.Action = strings.TrimSpace(rec.Action)
	if rec.Status == "" {
		rec.Status = domain.RunEvalRecPending
	}
	if rec.Target == "" {
		switch {
		case strings.HasPrefix(domain.NormalizeRunEvalAction("", rec.Action), "agent."):
			rec.Target = "agent"
		case rec.NodeID != "" || rec.Gate != nil:
			rec.Target = "workflow"
		}
	}
	return rec
}

func extractJSONObject(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "```") {
		raw = strings.TrimPrefix(raw, "```json")
		raw = strings.TrimPrefix(raw, "```JSON")
		raw = strings.TrimPrefix(raw, "```")
		if i := strings.LastIndex(raw, "```"); i >= 0 {
			raw = raw[:i]
		}
		raw = strings.TrimSpace(raw)
	}
	start := strings.Index(raw, "{")
	end := strings.LastIndex(raw, "}")
	if start < 0 || end <= start {
		return ""
	}
	return raw[start : end+1]
}
