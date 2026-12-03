package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"agentflow/internal/domain"
)

const (
	gateResultArtifactName = "__agentflow_gate_result"
	gateMissingRetryMarker = "__agentflow_missing_gate_result__"
)

type verificationRun struct {
	gate      domain.VerificationGate
	onFailure string
}

func gateResultPath(nodeID string, attempt int) string {
	return filepath.ToSlash(filepath.Join(".agentflow", "gate-results", safeRunnerPath(nodeID), fmt.Sprintf("attempt-%d.json", attempt)))
}

func gateResultContract(path string) domain.ArtifactContract {
	return domain.ArtifactContract{Name: gateResultArtifactName, Path: path, MediaType: "application/json", Required: false}
}

func clearGateResult(workspace, path string) error {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	return os.RemoveAll(filepath.Join(workspace, filepath.FromSlash(path)))
}

func readGateResult(workspace, path string) (*domain.GateResult, error) {
	return readGateResultFrom(workspaceOutputs(workspace), path)
}

func readGateResultFrom(outputs nodeOutputs, path string) (*domain.GateResult, error) {
	raw, err := outputs.readFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var result domain.GateResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("submit_gate_result payload is invalid: %w", err)
	}
	result.Decision = strings.ToLower(strings.TrimSpace(result.Decision))
	result.Reason = strings.TrimSpace(result.Reason)
	result.ActionRequired = strings.TrimSpace(result.ActionRequired)
	result.Summary = strings.TrimSpace(result.Summary)
	switch result.Decision {
	case "pass", "rework", "fail", "human":
	default:
		return nil, fmt.Errorf("submit_gate_result decision %q is invalid", result.Decision)
	}
	if result.Reason == "" {
		return nil, fmt.Errorf("submit_gate_result reason is required")
	}
	if result.Decision == "human" && result.ActionRequired == "" {
		return nil, fmt.Errorf("submit_gate_result actionRequired is required for human decisions")
	}
	if len(result.Route) > 0 && result.Decision != "pass" && result.Decision != "human" {
		return nil, fmt.Errorf("submit_gate_result route is only valid with pass or human decisions")
	}
	if len(result.Reason) > 4000 || len(result.ActionRequired) > 4000 || len(result.Summary) > 4000 || len(result.Findings) > 50 {
		return nil, fmt.Errorf("submit_gate_result exceeds size limits")
	}
	for _, finding := range result.Findings {
		if strings.TrimSpace(finding.Title) == "" || len(finding.Title) > 500 || len(finding.Severity) > 64 || len(finding.Evidence) > 4000 {
			return nil, fmt.Errorf("submit_gate_result contains an invalid finding")
		}
	}
	return &result, nil
}

// applyGateResult maps an Agent terminal decision onto the engine's failure
// pipeline. rejectTarget is the node's configured RejectTo: a rework decision
// without a valid reject target cannot be routed upstream, so it degrades to a
// terminal fail instead of failing with a misleading "upstream rework" error.
func applyGateResult(result *domain.GateResult, rejectTarget string) (error, string, bool) {
	if result == nil {
		return nil, "", false
	}
	switch result.Decision {
	case "pass":
		return nil, "", false
	case "rework":
		if strings.TrimSpace(rejectTarget) == "" {
			return fmt.Errorf("agent requested rework but this node has no rework target (rejectTo); treated as fail: %s", result.Reason), "fail", false
		}
		return fmt.Errorf("agent requested upstream rework: %s", result.Reason), "reject", true
	case "fail":
		return fmt.Errorf("agent submitted terminal failure: %s", result.Reason), "fail", false
	case "human":
		return fmt.Errorf("agent requested human confirmation: %s", result.Reason), "human", false
	default:
		return fmt.Errorf("unsupported agent terminal decision %q", result.Decision), "fail", false
	}
}

func appendSubmitGateInstruction(prompt, rejectTarget string, retry bool) string {
	if retry {
		return "No valid terminal node result was received. Do not repeat the task or respond with text alone. Immediately call submit_gate_result from MCP service agentflow-gate (some CLIs add a service prefix, such as mcp__agentflow-gate__submit_gate_result or agentflow-gate_submit_gate_result), with pass, rework, fail or human and a concrete reason. For pass or human, route may specify a routing label. For human, actionRequired must state exactly what a person needs to confirm. The node is complete only after the tool call succeeds."
	}
	reworkInstruction := "- rework: an upstream node must redo work; the platform automatically returns to that node."
	if strings.TrimSpace(rejectTarget) == "" {
		reworkInstruction = "- rework: no upstream rework target is configured, so this decision is unavailable. Use fail to terminate."
	} else {
		reworkInstruction = fmt.Sprintf("- rework: upstream node %s must redo work; the platform automatically returns to it.", rejectTarget)
	}
	return strings.TrimRight(prompt, "\n") + fmt.Sprintf("\n\n# Submit the terminal node decision\n\nWhen the task is complete, call submit_gate_result from the MCP service agentflow-gate (some CLIs add a service prefix, such as mcp__agentflow-gate__submit_gate_result or agentflow-gate_submit_gate_result; use the actual name in the tool list) with exactly one terminal decision:\n- pass: the task completed successfully; the platform advances to downstream nodes according to route, if provided.\n%s\n- fail: this node cannot complete or encountered an unrecoverable error; the platform marks it failed without returning upstream.\n- human: reliable automatic judgment is impossible or a person must decide; the platform pauses for human confirmation. actionRequired is mandatory and must specify exactly what needs confirmation or decision. route may also be submitted; routing follows it only after human approval, and it is discarded if sent upstream for rework.\n\nChoose based on actual evidence. Do not use fail in place of rework or human to conceal a definite failure. reason must explain the factual basis for the decision. For rework, actionRequired can describe what must be revised. findings and evidence are optional. A report or final reply is not a substitute for the tool call. If no custom artifact file is configured for the node and the conclusion uses Knowledge Base content, output the complete conclusion with [[knowledge:<id>]] markers as the final reply; do not overwrite it with only a short acknowledgement after submitting the decision. The node is complete only when this tool call succeeds.", reworkInstruction)
}
