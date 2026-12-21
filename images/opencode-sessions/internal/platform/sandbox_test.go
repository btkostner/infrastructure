package platform

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/btkostner/infrastructure/images/opencode-sessions/internal/session"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)
func TestSandboxOwnerChainRequiresControllerUIDAndKind(t *testing.T) {
	controller := true
	sandbox := &unstructured.Unstructured{}
	sandbox.SetOwnerReferences([]metav1.OwnerReference{{UID: types.UID("claim-uid"), Kind: "SandboxClaim", Controller: &controller}})
	if !ownedBy(sandbox, types.UID("claim-uid"), "SandboxClaim") {
		t.Fatal("sandbox with current Claim controller was rejected")
	}
	if ownedBy(sandbox, types.UID("other-claim"), "SandboxClaim") || ownedBy(sandbox, types.UID("claim-uid"), "Other") {
		t.Fatal("sandbox accepted a mismatched claim UID or owner kind")
	}
	nonController := false
	sandbox.SetOwnerReferences([]metav1.OwnerReference{{UID: types.UID("claim-uid"), Kind: "SandboxClaim", Controller: &nonController}})
	if ownedBy(sandbox, types.UID("claim-uid"), "SandboxClaim") {
		t.Fatal("sandbox accepted a non-controller owner")
	}
}
func TestEnsureClaimCreatesNativeClaimAndDoesNotRewriteLegacyClaim(t *testing.T) {
	const rootID = "01234567890123456789012345678901"
	const claimUID = types.UID("claim-uid")
	for _, legacy := range []bool{false, true} {
		t.Run(map[bool]string{false: "native", true: "legacy"}[legacy], func(t *testing.T) {
			patches := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path != "/apis/extensions.agents.x-k8s.io/v1beta1/namespaces/workers/sandboxclaims/"+objectName(rootID) {
					t.Errorf("claim API path = %q", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				if r.Method == http.MethodGet && legacy {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"apiVersion": "extensions.agents.x-k8s.io/v1beta1", "kind": "SandboxClaim",
						"metadata": map[string]any{"name": objectName(rootID), "namespace": "workers", "uid": claimUID},
						"spec": map[string]any{"env": []any{map[string]any{"name": "OPENCODE_WORKER_ID", "value": rootID}}},
						"status": map[string]any{"sandbox": map[string]any{"name": "sandbox"}},
					})
					return
				}
				if r.Method == http.MethodGet {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				if r.Method != http.MethodPatch {
					t.Errorf("unexpected claim API method %s", r.Method)
					w.WriteHeader(http.StatusMethodNotAllowed)
					return
				}
				patches++
				var claim map[string]any
				if err := json.NewDecoder(r.Body).Decode(&claim); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				spec := claim["spec"].(map[string]any)
				if _, exists := spec["env"]; exists {
					t.Error("native claim must not override template environment")
				}
				podMeta := spec["additionalPodMetadata"].(map[string]any)
				labels := podMeta["labels"].(map[string]any)
				if labels["sandbox.users.io/root"] != rootID {
					t.Errorf("native Pod root label = %v", labels["sandbox.users.io/root"])
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"apiVersion": "extensions.agents.x-k8s.io/v1beta1", "kind": "SandboxClaim",
					"metadata": map[string]any{"name": objectName(rootID), "namespace": "workers", "uid": claimUID},
				})
			}))
			defer server.Close()
			client, err := dynamic.NewForConfig(&rest.Config{Host: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			bridge := &Bridge{client: client, namespace: "workers", pool: "pool"}
			gotUID, _, err := bridge.EnsureClaim(t.Context(), session.Root{ID: rootID})
			if err != nil || gotUID != string(claimUID) {
				t.Fatalf("EnsureClaim = %q, %v", gotUID, err)
			}
			if legacy && patches != 0 {
				t.Fatal("existing legacy claim was patched")
			}
			if !legacy && patches != 1 {
				t.Fatalf("native claim patches = %d, want 1", patches)
			}
		})
	}
}

func TestScaleTargetDoesNotOwnReplicas(t *testing.T) {
	scale := scaleTargetObject("oc-root", "developer", Selector("oc-root"))
	spec := scale["spec"].(map[string]any)
	if _, managed := spec["replicas"]; managed {
		t.Fatal("coordinator scale target must leave spec.replicas to KEDA")
	}
}

func TestScaledObjectIdleGrace(t *testing.T) {
	for _, tc := range []struct {
		name    string
		grace   time.Duration
		seconds int64
	}{
		{"production", 30 * time.Minute, 1800},
		{"accelerated pilot", 2 * time.Minute, 120},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scaledObject := scaledObjectObject("oc-root", "developer", tc.grace)
			spec := scaledObject["spec"].(map[string]any)
			if spec["maxReplicaCount"] != 1 {
				t.Fatalf("maxReplicaCount = %v, want 1", spec["maxReplicaCount"])
			}
			if spec["cooldownPeriod"] != tc.seconds {
				t.Fatalf("cooldownPeriod = %v, want %d seconds", spec["cooldownPeriod"], tc.seconds)
			}
		})
	}
}

func TestDesiredReplicasReadsKEDAField(t *testing.T) {
	for _, want := range []int64{0, 1} {
		obj := map[string]any{"spec": map[string]any{"replicas": want}}
		got, err := desiredReplicas(obj)
		if err != nil || got != want {
			t.Fatalf("desired replicas = %d, %v; want %d", got, err, want)
		}
	}
}

func TestDeleteClaimWaitsForConfirmedAbsence(t *testing.T) {
	const rootID = "01234567890123456789012345678901"
	const claimUID = types.UID("claim-uid")
	const claimPath = "/apis/extensions.agents.x-k8s.io/v1beta1/namespaces/workers/sandboxclaims/oc-012345678901234567890123"
	for _, tc := range []struct {
		name         string
		recordedUID  string
		workerID     string
		getStatus    int
		terminating  bool
		delete       bool
		deleteStatus int
		wantGone     bool
		wantErr      bool
	}{
		{name: "deletion accepted", recordedUID: string(claimUID), delete: true},
		{name: "deletion raced", recordedUID: string(claimUID), delete: true, deleteStatus: http.StatusNotFound},
		{name: "deletion conflict", recordedUID: string(claimUID), delete: true, deleteStatus: http.StatusConflict, wantErr: true},
		{name: "terminating", recordedUID: string(claimUID), terminating: true},
		{name: "confirmed absent", recordedUID: string(claimUID), getStatus: http.StatusNotFound, wantGone: true},
		{name: "unreadable", recordedUID: string(claimUID), getStatus: http.StatusForbidden, wantErr: true},
		{name: "different incarnation", recordedUID: "new-uid", workerID: rootID, wantErr: true},
		{name: "interrupted claim recording", workerID: rootID, delete: true},
		{name: "unrecorded claim for another root", workerID: rootID[:24] + "aaaaaaaa", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deletes := make(chan metav1.DeleteOptions, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != claimPath {
					t.Errorf("claim API path = %q, want %q", r.URL.Path, claimPath)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				switch r.Method {
				case http.MethodGet:
					if tc.getStatus != 0 {
						w.WriteHeader(tc.getStatus)
						return
					}
					metadata := map[string]any{"uid": claimUID, "resourceVersion": "3"}
					if tc.terminating {
						metadata["deletionTimestamp"] = "2026-01-01T00:00:00Z"
					}
					if err := json.NewEncoder(w).Encode(map[string]any{
						"apiVersion": "extensions.agents.x-k8s.io/v1beta1", "kind": "SandboxClaim", "metadata": metadata,
						"spec": map[string]any{"env": []any{map[string]any{"name": "OPENCODE_WORKER_ID", "value": tc.workerID}}},
					}); err != nil {
						t.Error(err)
					}
				case http.MethodDelete:
					var options metav1.DeleteOptions
					if err := json.NewDecoder(r.Body).Decode(&options); err != nil {
						t.Error(err)
					}
					select {
					case deletes <- options:
					default:
						t.Error("duplicate claim deletion")
					}
					if tc.deleteStatus != 0 {
						w.WriteHeader(tc.deleteStatus)
					} else {
						_, _ = io.WriteString(w, `{"apiVersion":"v1","kind":"Status","status":"Success"}`)
					}
				default:
					t.Errorf("unexpected claim API method %s", r.Method)
					w.WriteHeader(http.StatusMethodNotAllowed)
				}
			}))
			defer server.Close()
			client, err := dynamic.NewForConfig(&rest.Config{Host: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			b := &Bridge{client: client, namespace: "workers"}
			gone, err := b.DeleteClaim(t.Context(), session.Root{ID: rootID, ClaimUID: tc.recordedUID})
			if gone != tc.wantGone || (err != nil) != tc.wantErr {
				t.Fatalf("DeleteClaim = %t, %v; want gone=%t, error=%t", gone, err, tc.wantGone, tc.wantErr)
			}
			select {
			case options := <-deletes:
				if !tc.delete {
					t.Fatal("unexpected claim deletion")
				}
				if options.PropagationPolicy == nil || *options.PropagationPolicy != metav1.DeletePropagationForeground ||
					options.Preconditions == nil || options.Preconditions.UID == nil || *options.Preconditions.UID != claimUID ||
					options.Preconditions.ResourceVersion == nil || *options.Preconditions.ResourceVersion != "3" {
					t.Fatalf("deletion must be foreground and fenced by the observed claim: %+v", options)
				}
			default:
				if tc.delete {
					t.Fatal("expected claim deletion")
				}
			}
		})
	}
}
