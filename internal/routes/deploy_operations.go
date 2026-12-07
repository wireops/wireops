package routes

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/pocketbase/pocketbase/core"

	"github.com/wireops/wireops/internal/protocol"
	"github.com/wireops/wireops/internal/rbac"
	"github.com/wireops/wireops/internal/sync"
)

func (rr routeRegistrar) enqueueDeployOperation(e *core.RequestEvent) error {
	id := e.Request.PathValue("id")
	stack, err := rr.app.FindRecordById("stacks", id)
	if err != nil {
		return e.NotFoundError("Stack not found.", nil)
	}

	var body struct {
		ExpectedCommit string `json:"expected_commit"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(e.Response, e.Request.Body, 4096))
	if err := decoder.Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		return e.BadRequestError("Invalid sync request body.", nil)
	}
	if err := decoder.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		return e.BadRequestError("Invalid sync request body.", nil)
	}
	expected := strings.ToLower(body.ExpectedCommit)
	if expected != "" {
		if _, err := hex.DecodeString(expected); len(expected) != 40 || err != nil {
			return e.BadRequestError("expected_commit must be a full 40-character Git SHA.", nil)
		}
		if stack.GetString("source_type") == "local" {
			return e.BadRequestError("expected_commit requires a Git-managed stack.", nil)
		}
	}
	if !rr.workerOnline(e, id) {
		return nil
	}
	operationID, err := rr.scheduler.EnqueueDeployOperation(id, e.Auth.Id, expected)
	if err != nil {
		return e.InternalServerError("Could not record the deploy operation.", err)
	}
	return e.JSON(http.StatusOK, map[string]string{"status": "triggered", "operation_id": operationID})
}

func (rr routeRegistrar) getDeployOperation(e *core.RequestEvent) error {
	op, err := rr.app.FindRecordById(sync.DeployOperationsCollection, e.Request.PathValue("id"))
	if err != nil {
		return e.NotFoundError("Deploy operation not found.", nil)
	}
	var health map[string]any
	if err := op.UnmarshalJSONField("health", &health); err != nil || health == nil {
		health = map[string]any{"state": "unknown", "reason": "No Docker health observation was recorded for this operation.", "observed_at": nil}
	}
	var imageDigests protocol.ImageDigestObservation
	if err := op.UnmarshalJSONField("image_digests", &imageDigests); err != nil || imageDigests.State == "" {
		imageDigests = protocol.ImageDigestObservation{State: "unavailable", Reason: "No image digest observation was recorded for this operation."}
	}
	result := map[string]any{
		"operation_id":      op.Id,
		"stack_id":          op.GetString("stack"),
		"trigger":           op.GetString("trigger"),
		"requested_by":      op.GetString("requested_by"),
		"state":             op.GetString("state"),
		"expected_commit":   op.GetString("expected_commit"),
		"observed_commit":   op.GetString("observed_commit"),
		"deployed_commit":   op.GetString("deployed_commit"),
		"deployed_version":  op.GetInt("deployed_version"),
		"stack_status":      op.GetString("stack_status"),
		"sync_log_id":       op.GetString("sync_log"),
		"busy_operation_id": op.GetString("busy_operation_id"),
		"busy_sync_log_id":  op.GetString("busy_sync_log_id"),
		"error":             op.GetString("error"),
		"queued_at":         op.GetDateTime("queued_at"),
		"started_at":        op.GetDateTime("started_at"),
		"finished_at":       op.GetDateTime("finished_at"),
		"health":            health,
		"image_digests":     imageDigests,
	}
	if id := op.GetString("sync_log"); id != "" && rbac.Can(e, rbac.CapViewLogs) {
		if entry, err := rr.app.FindRecordById("sync_logs", id); err == nil {
			result["sync_log_status"] = entry.GetString("status")
			result["output"] = entry.GetString("output")
		}
	}
	return e.JSON(http.StatusOK, result)
}
