package tools

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/wireops/wireops/mcp/client"
	"github.com/wireops/wireops/mcp/models"
)

const deployTestOperationID = "deployop0000001"
const deployTestStackID = "stack0000000001"

func TestDeployStackReturnsAndObservesOnlyItsOperation(t *testing.T) {
	for _, tc := range []struct {
		state string
		wait  bool
	}{
		{"queued", false},
		{"success", true},
		{"busy", true},
		{"commit_mismatch", true},
		{"noop", true},
	} {
		t.Run(tc.state, func(t *testing.T) {
			var posts, reads atomic.Int32
			sha := strings.Repeat("a", 40)
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /api/custom/me":
					writeFixture(w, `{"features":["deploy_operations_v1"]}`)
				case "POST /api/custom/stacks/" + deployTestStackID + "/sync":
					posts.Add(1)
					var body struct {
						ExpectedCommit string `json:"expected_commit"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ExpectedCommit != sha {
						t.Errorf("unexpected guarded request: %+v, %v", body, err)
					}
					writeFixture(w, fmt.Sprintf(`{"status":"triggered","operation_id":%q}`, deployTestOperationID))
				case "GET /api/custom/deploy-operations/" + deployTestOperationID:
					reads.Add(1)
					writeFixture(w, fmt.Sprintf(`{"operation_id":%q,"state":%q,"health":{"state":"healthy"},"image_digests":{"state":"observed"}}`, deployTestOperationID, tc.state))
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer backend.Close()

			_, out, err := deployStack(client.New(backend.URL))(ctxWithKey(), nil, models.DeployStackInput{
				StackID: deployTestStackID, Wait: tc.wait, ExpectedCommit: sha,
			})
			if err != nil {
				t.Fatal(err)
			}
			result := out.(map[string]any)
			if result["operation_id"] != deployTestOperationID || posts.Load() != 1 {
				t.Fatalf("unexpected deploy receipt: %+v, posts=%d", result, posts.Load())
			}
			if tc.wait {
				if result["state"] != tc.state || result["completed"] != true || result["timed_out"] != false ||
					result["image_digests"] == nil || reads.Load() != 1 {
					t.Fatalf("unexpected waited result: %+v, reads=%d", result, reads.Load())
				}
			} else if result["status"] != "triggered" || reads.Load() != 0 {
				t.Fatalf("unexpected immediate response: %+v, reads=%d", result, reads.Load())
			}
		})
	}
}

func TestDeployStackWaitTimeoutCanBeResumedWithoutAnotherTrigger(t *testing.T) {
	var posts atomic.Int32
	var completed atomic.Bool
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "POST /api/custom/stacks/" + deployTestStackID + "/sync":
			posts.Add(1)
			writeFixture(w, fmt.Sprintf(`{"status":"triggered","operation_id":%q}`, deployTestOperationID))
		case "GET /api/custom/deploy-operations/" + deployTestOperationID:
			state := "running"
			if completed.Load() {
				state = "success"
			}
			writeFixture(w, fmt.Sprintf(`{"operation_id":%q,"state":%q}`, deployTestOperationID, state))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer backend.Close()

	c := client.New(backend.URL)
	_, out, err := deployStack(c)(ctxWithKey(), nil, models.DeployStackInput{
		StackID: deployTestStackID, Wait: true, TimeoutSeconds: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	timedOut := out.(map[string]any)
	if timedOut["operation_id"] != deployTestOperationID || timedOut["state"] != "running" ||
		timedOut["timed_out"] != true || timedOut["completed"] != false {
		t.Fatalf("unexpected timeout: %+v", timedOut)
	}
	completed.Store(true)
	_, out, err = getDeployOperation(c)(ctxWithKey(), nil, models.GetDeployOperationInput{
		OperationID: deployTestOperationID, KnownStatus: "running", WaitSeconds: 8,
	})
	if err != nil {
		t.Fatal(err)
	}
	observed := out.(map[string]any)
	if observed["state"] != "success" || observed["completed"] != true || posts.Load() != 1 {
		t.Fatalf("unexpected resumed result: %+v, posts=%d", observed, posts.Load())
	}
}

func TestDeployStackLegacyServerDoesNotPretendToTrackOrGuardTheCommit(t *testing.T) {
	var posts atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/custom/me":
			writeFixture(w, `{"version":"v1.0.22"}`)
		case "POST /api/custom/stacks/" + deployTestStackID + "/sync":
			posts.Add(1)
			writeFixture(w, `{"status":"triggered"}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer backend.Close()

	handler := deployStack(client.New(backend.URL))
	_, _, err := handler(ctxWithKey(), nil, models.DeployStackInput{StackID: deployTestStackID, ExpectedCommit: strings.Repeat("a", 40)})
	if err == nil || !strings.Contains(err.Error(), "does not support expected_commit") || posts.Load() != 0 {
		t.Fatalf("guarded request must not be sent to a legacy server: err=%v posts=%d", err, posts.Load())
	}
	_, out, err := handler(ctxWithKey(), nil, models.DeployStackInput{StackID: deployTestStackID, Wait: true})
	if err != nil {
		t.Fatal(err)
	}
	receipt := out.(map[string]any)
	if receipt["status"] != "triggered" || receipt["operation_id"] != nil ||
		!strings.Contains(fmt.Sprint(receipt["_notice"]), "did not return a usable operation_id") || posts.Load() != 1 {
		t.Fatalf("unexpected legacy response: %+v, posts=%d", receipt, posts.Load())
	}
}

func TestDeployStackObservationFailureReturnsTheOperationID(t *testing.T) {
	var posts atomic.Int32
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts.Add(1)
			writeFixture(w, fmt.Sprintf(`{"status":"triggered","operation_id":%q}`, deployTestOperationID))
			return
		}
		http.Error(w, "restarting", http.StatusServiceUnavailable)
	}))
	defer backend.Close()
	_, out, err := deployStack(client.New(backend.URL))(ctxWithKey(), nil, models.DeployStackInput{StackID: deployTestStackID, Wait: true})
	if err != nil {
		t.Fatal(err)
	}
	result := out.(map[string]any)
	if result["operation_id"] != deployTestOperationID ||
		!strings.Contains(fmt.Sprint(result["_notice"]), "Resume with get_deploy_operation") || posts.Load() != 1 {
		t.Fatalf("lost operation after a read failure: %+v, posts=%d", result, posts.Load())
	}
}
