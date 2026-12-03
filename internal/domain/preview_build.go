package domain

import (
	"fmt"
	"strings"
)

// StripPreviewBuild removes the synthetic preview node so the LOOP
// catalog never persists an engine-injected step.
func StripPreviewBuild(wf WorkflowDefinition) WorkflowDefinition {
	nodes := make([]WorkflowNode, 0, len(wf.Nodes))
	for _, node := range wf.Nodes {
		if IsPreviewBuildNode(node.ID) {
			continue
		}
		nodes = append(nodes, node)
	}
	edges := make([]WorkflowEdge, 0, len(wf.Edges))
	for _, edge := range wf.Edges {
		if IsPreviewBuildNode(edge.Source) || IsPreviewBuildNode(edge.Target) {
			continue
		}
		edges = append(edges, edge)
	}
	wf.Nodes = nodes
	wf.Edges = edges
	return wf
}

// AttachPreviewBuild guarantees the preview build node exists when the
// contract is enabled. A user-placed node keeps its own position and edges
// (the canvas allows inserting the build anywhere in the flow); only when the
// node is missing is it appended after every current success sink.
func AttachPreviewBuild(wf WorkflowDefinition) (WorkflowDefinition, error) {
	if wf.Preview != nil {
		preview := *wf.Preview
		wf.Preview = &preview
	}
	if err := wf.Preview.Validate(); err != nil {
		return wf, err
	}
	if !wf.Preview.Static() {
		return StripPreviewBuild(wf), nil
	}
	for i, node := range wf.Nodes {
		if IsPreviewBuildNode(node.ID) {
			// Older catalog definitions may already contain the preview node.
			// Preserve branch-aware joins and refresh the executor owned by the preview contract.
			wf.Nodes = append([]WorkflowNode(nil), wf.Nodes...)
			if wf.Nodes[i].JoinRule == "" {
				wf.Nodes[i].JoinRule = "none_failed_min_one_success"
			}
			if wf.Nodes[i].ExecutorID != wf.Preview.SelectedExecutorID() {
				wf.Nodes[i].ExecutorID = wf.Preview.SelectedExecutorID()
			}

			return wf, nil
		}
	}
	node := PreviewBuildNode(wf)
	sinks := previewSuccessSinks(wf)
	wf.Nodes = append(wf.Nodes, node)
	for i, source := range sinks {
		wf.Edges = append(wf.Edges, WorkflowEdge{
			ID:     fmt.Sprintf("%s-%d", PreviewBuildEdgeID, i+1),
			Source: source,
			Target: node.ID,
			When:   "success",
		})
	}
	return wf, nil
}

func PreviewBuildNode(wf WorkflowDefinition) WorkflowNode {
	contract := wf.Preview
	x, y := previewBuildPosition(wf.Nodes)
	return WorkflowNode{
		ID:              PreviewBuildNodeID,
		Name:            "Build static site",
		Type:            "agent",
		AgentID:         PreviewBuildAgentID,
		ExecutorID:      contract.SelectedExecutorID(),
		ExecutionScope:  ExecutionScopeRun,
		JoinRule:        "none_failed_min_one_success",
		ArtifactOutputs: []ArtifactContract{PreviewBuildArtifact(contract)},
		OnFailure:       "fail",
		RetryStrategy:   "targeted_fix",
		CarryOver:       []string{"last_error"},
		MaxAttempts:     2,
		MaxReworks:      1,
		Position:        Position{X: x, Y: y},
	}
}

func PreviewBuildAgent(contract *PreviewContract) AgentDefinition {
	executorID := contract.SelectedExecutorID()
	model := ""
	if executorID != "" {
		model = contract.ModelOrDefault()
	}
	return AgentDefinition{
		ID:              PreviewBuildAgentID,
		Name:            "Build static site",
		Description:     "System step: build a hostable static site and archive it for preview.",
		ExecutorID:      executorID,
		Model:           model,
		Prompt:          PreviewBuildPrompt(contract),
		ArtifactOutputs: []ArtifactContract{PreviewBuildArtifact(contract)},
		Loop: AgentLoopPolicy{
			Enabled:       true,
			MaxIterations: 2,
			ExitCondition: "all_gates_pass",
			OnExhausted:   "fail",
		},
	}
}

func PreviewBuildArtifact(contract *PreviewContract) ArtifactContract {
	return ArtifactContract{
		Name:     "frontend-preview",
		Path:     contract.EntryRel(),
		Required: true,
	}
}

func PreviewBuildPrompt(contract *PreviewContract) string {
	source := contract.SourceOrDist()
	index := contract.Index()
	entry := contract.EntryRel()
	return "Build the frontend application in the current workspace into an independently hostable static site. Do not require the user to write a build script.\n\n" +
		"AgentFlow appends this build step when Frontend preview is enabled on a LOOP. The workspace may contain one or more repository subdirectories; upstream nodes have completed implementation and testing. After the build, the platform packages the static directory and removes the workspace.\n\n" +
		"### Steps\n\n" +
		"1. Identify the frontend project (package.json, Vite, webpack, rspack, Next static export, etc.).\n" +
		"2. If the workspace contains no frontend project (no Vite/webpack/Next configuration, package.json with frontend dependencies or index.html), do not create a new project or handwritten preview. Do not create `" + source + "/" + index + "`; explain the reason and finish.\n" +
		"3. Install dependencies and run the production build. Do not start a development server.\n" +
		"4. Production assets must use relative roots: set Vite `base: './'`, webpack/rspack `publicPath: 'auto'` or `'./'`. Do not set `base: '/'` or hard-code site-root asset paths.\n" +
		"5. Do not depend on a development server. When opening the preview, the user can configure a backend address and the gateway routes fetch/XHR to it. Do not create a separate absolute API just for preview.\n" +
		"6. Put final browsable static files in workspace-root `" + source + "/`; the entry file must be `" + index + "`. If artifacts are in a repository subdirectory, copy or synchronize them to workspace-root `" + source + "/`。\n" +
		"7. Do not change git remote or commit unrelated files. On build failure, use the logs to fix only failed items and retry.\n\n" +
		"### Completion criteria\n\n" +
		"- Static entry point `" + entry + "` must exist, open directly, and have its referenced JS/CSS/assets in the same directory tree.\n" +
		"- Entry and chunk asset URLs must be relative (`./assets/...`), not dependent on site-root `/assets/`.\n" +
		"- Do not leave a development server requiring `npm run dev`.\n\n" +
		"### Prohibited\n\n" +
		"- Use only existing repositories; do not create unrelated projects.\n" +
		"- Do not fabricate a static site in a non-frontend repository to satisfy the artifact contract.\n" +
		"- Do not copy source code, node_modules or .git into " + source + "。\n"
}

func previewSuccessSinks(wf WorkflowDefinition) []string {
	outgoing := map[string]bool{}
	for _, edge := range wf.Edges {
		if strings.TrimSpace(edge.When) != "" && !strings.EqualFold(edge.When, "success") {
			continue
		}
		outgoing[edge.Source] = true
	}
	sinks := make([]string, 0, len(wf.Nodes))
	for _, node := range wf.Nodes {
		if outgoing[node.ID] {
			continue
		}
		sinks = append(sinks, node.ID)
	}
	return sinks
}

func previewBuildPosition(nodes []WorkflowNode) (float64, float64) {
	if len(nodes) == 0 {
		return 110, 120
	}
	maxX, maxY := nodes[0].Position.X, nodes[0].Position.Y
	for _, node := range nodes[1:] {
		if node.Position.X > maxX {
			maxX = node.Position.X
		}
		if node.Position.Y > maxY {
			maxY = node.Position.Y
		}
	}
	return maxX + 280, maxY
}
