package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"agentflow/internal/domain"
)

const workspacePreviewServiceToolName = "workbench_preview_service"

var workspacePreviewServiceTool = agentToolDescriptor{
	Name:        workspacePreviewServiceToolName,
	Kind:        "workspace",
	Description: "Manage development services that persist across turns in a Docker workspace. Use start with a foreground command for each frontend and backend service. Reuse an already running service of the same name. Use status to inspect process state and stop to terminate it. To restart or change the command, stop before start. Verify that the port is reachable with browser tools, then give the user the localhost address.",
	InputSchema: json.RawMessage("{\"type\":\"object\",\"properties\":{\"operation\":{\"type\":\"string\",\"enum\":[\"start\",\"status\",\"stop\"]},\"name\":{\"type\":\"string\",\"pattern\":\"^[a-z0-9][a-z0-9-]{0,63}$\"},\"command\":{\"type\":\"string\",\"description\":\"Used only for start. Foreground startup command relative to the workspace root, for example cd frontend && npm run dev\"}},\"required\":[\"operation\",\"name\"],\"additionalProperties\":false}"),
}

func (h *agentToolGateway) callWorkspacePreviewService(ctx context.Context, s *AgentToolSession, run domain.Run, args map[string]any) (string, error) {
	if s.RuntimeMode != domain.AssistantModeWorkspace || !h.nativeToolTurnActive(ctx, s) {
		return "", errAgentToolForbidden
	}
	if !run.IsWorkspace() && !sopStopped(run) {
		return "", errors.New("The LOOP is running. Pause it before taking over the workspace.")
	}
	for key, value := range args {
		if key != "operation" && key != "name" && key != "command" {
			return "", errors.New("Preview service accepts only operation, name and command")
		}
		if _, ok := value.(string); !ok {
			return "", fmt.Errorf("Preview service argument %s must be a string", key)
		}
	}
	var req domain.WorkspacePreviewServiceRequest
	req.Operation, _ = args["operation"].(string)
	req.Name, _ = args["name"].(string)
	req.Command, _ = args["command"].(string)
	if err := req.Validate(); err != nil {
		return "", err
	}
	if req.Operation == "start" {
		input, _ := json.Marshal(req)
		if label, external := nativeExternalWrite(input); external {
			return "", fmt.Errorf("Preview tools are only for starting development services. For %s, use native workspace commands subject to approval.", label)
		}
	}
	state, err := h.engine.WorkspacePreviewService(ctx, run, req)
	if err != nil {
		return "", errors.New(redactAgentToolResult(err.Error(), s.User))
	}
	raw, err := json.Marshal(state)
	return string(raw), err
}
