package tools

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/wireops/wireops/internal/protocol"
	"github.com/wireops/wireops/mcp/client"
	"github.com/wireops/wireops/mcp/models"
)

const deployOperationPollInterval = time.Second
const deployOperationMaxReadWaitSeconds = 30

var deployOperationID = regexp.MustCompile(`^[a-z0-9]{15}$`)

func deployStack(c *client.Client) mcp.ToolHandlerFor[models.DeployStackInput, any] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in models.DeployStackInput) (*mcp.CallToolResult, any, error) {
		apiKey, err := apiKeyFrom(ctx)
		if err != nil {
			return nil, nil, err
		}
		stackID, err := resolveStackInput(ctx, c, apiKey, in.StackID, in.Stack)
		if err != nil {
			return nil, nil, err
		}
		if in.ExpectedCommit != "" {
			// Older servers ignore the body of /sync. Check a fresh, explicit
			// feature advertisement before giving one a guarded request.
			var server struct {
				Features []string `json:"features"`
			}
			if err := c.Get(ctx, apiKey, "/api/custom/me", nil, &server); err != nil {
				return nil, nil, fmt.Errorf("check expected_commit support before triggering sync: %w", err)
			}
			if !slices.Contains(server.Features, protocol.FeatureDeployOperationsV1) {
				return nil, nil, fmt.Errorf("this server does not support expected_commit; no sync was sent")
			}
		}

		body := struct {
			ExpectedCommit string `json:"expected_commit,omitempty"`
		}{ExpectedCommit: in.ExpectedCommit}
		var receipt map[string]any
		path := "/api/custom/stacks/" + url.PathEscape(stackID) + "/sync"
		if err := c.Post(ctx, apiKey, path, nil, body, &receipt); err != nil {
			return nil, nil, err
		}
		if receipt == nil {
			receipt = map[string]any{}
		}
		id, _ := receipt["operation_id"].(string)
		if !deployOperationID.MatchString(id) {
			receipt["_notice"] = "The server accepted the sync but did not return a usable operation_id. This request cannot be followed by ID. Check the stack's status before sending another deploy."
			return nil, receipt, nil
		}
		if !in.Wait {
			return nil, receipt, nil
		}

		outcome, err := observeDeployOperation(ctx, c, apiKey, id, "", clampWaitTimeout(in.TimeoutSeconds))
		if err != nil {
			outcome["_notice"] = fmt.Sprintf("Sync was queued. Observation failed: %v. Resume with get_deploy_operation and the same operation_id.", err)
		}
		return nil, outcome, nil
	}
}

func getDeployOperation(c *client.Client) mcp.ToolHandlerFor[models.GetDeployOperationInput, any] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in models.GetDeployOperationInput) (*mcp.CallToolResult, any, error) {
		apiKey, err := apiKeyFrom(ctx)
		if err != nil {
			return nil, nil, err
		}
		if !deployOperationID.MatchString(in.OperationID) {
			return nil, nil, fmt.Errorf("operation_id must be the 15-character ID returned by deploy_stack")
		}
		timeout := time.Duration(max(0, min(deployOperationMaxReadWaitSeconds, in.WaitSeconds))) * time.Second
		outcome, err := observeDeployOperation(ctx, c, apiKey, in.OperationID, in.KnownStatus, timeout)
		return nil, outcome, err
	}
}

func observeDeployOperation(ctx context.Context, c *client.Client, apiKey, id, knownStatus string, timeout time.Duration) (map[string]any, error) {
	outcome := map[string]any{"operation_id": id}
	path := "/api/custom/deploy-operations/" + url.PathEscape(id)
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
		outcome["waited"] = true
		outcome["completed"] = false
		outcome["timed_out"] = false
	}

	for {
		var snapshot map[string]any
		if err := c.Get(ctx, apiKey, path, nil, &snapshot); err != nil {
			if timeout > 0 && ctx.Err() == context.DeadlineExceeded {
				break
			}
			return outcome, err
		}
		state, _ := snapshot["state"].(string)
		if snapshot["operation_id"] != id || state == "" {
			return outcome, fmt.Errorf("server returned an invalid deploy operation for %s", id)
		}
		outcome = snapshot
		if timeout == 0 {
			return outcome, nil
		}
		completed := deployOperationTerminal(state)
		outcome["waited"] = true
		outcome["completed"] = completed
		outcome["timed_out"] = false
		if completed || (knownStatus != "" && state != knownStatus) {
			return outcome, nil
		}
		timer := time.NewTimer(deployOperationPollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			if ctx.Err() == context.Canceled {
				return outcome, ctx.Err()
			}
		case <-timer.C:
			continue
		}
		break
	}
	outcome["timed_out"] = true
	outcome["_notice"] = "The observation timed out. Use get_deploy_operation with the same operation_id to see the result."
	return outcome, nil
}

func deployOperationTerminal(state string) bool {
	switch state {
	case "success", "error", "degraded", "noop", "busy", "commit_mismatch":
		return true
	default:
		return false
	}
}
