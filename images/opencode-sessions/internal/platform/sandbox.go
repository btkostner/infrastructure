package platform

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/btkostner/infrastructure/images/opencode-sessions/internal/session"
	"github.com/btkostner/infrastructure/images/opencode-sessions/internal/worker"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
)

var (
	sessionScaleGVR = schema.GroupVersionResource{Group: "sessions.btkostner.network", Version: "v1alpha1", Resource: "sessionscales"}
	claimGVR        = schema.GroupVersionResource{Group: "extensions.agents.x-k8s.io", Version: "v1beta1", Resource: "sandboxclaims"}
	sandboxGVR      = schema.GroupVersionResource{Group: "agents.x-k8s.io", Version: "v1beta1", Resource: "sandboxes"}
	scaledObjectGVR = schema.GroupVersionResource{Group: "keda.sh", Version: "v1alpha1", Resource: "scaledobjects"}
	podGVR          = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
)

type Bridge struct {
	client          dynamic.Interface
	namespace, pool string
	sessions        *session.Store
	workerPassword  string
	idleGrace       time.Duration
	httpClient      *http.Client
}

func NewBridge(c dynamic.Interface, store *session.Store, namespace, pool, password string, idleGrace time.Duration) *Bridge {
	return &Bridge{client: c, namespace: namespace, pool: pool, sessions: store, workerPassword: password, idleGrace: idleGrace, httpClient: &http.Client{}}
}

func objectName(root string) string { return "oc-" + root[:24] }
func scaleTargetObject(name, namespace, selector string) map[string]any {
	return map[string]any{
		"apiVersion": "sessions.btkostner.network/v1alpha1",
		"kind":       "SessionScale",
		"metadata":   map[string]any{"name": name, "namespace": namespace},
		"spec":       map[string]any{"selector": selector},
	}
}

func scaledObjectObject(name, namespace string, idleGrace time.Duration) map[string]any {
	return map[string]any{
		"apiVersion": "keda.sh/v1alpha1",
		"kind":       "ScaledObject",
		"metadata":   map[string]any{"name": name, "namespace": namespace},
		"spec": map[string]any{
			"pollingInterval": 5,
			"cooldownPeriod":  int64(idleGrace / time.Second),
			"maxReplicaCount": 1,
			"scaleTargetRef":  map[string]any{"apiVersion": "sessions.btkostner.network/v1alpha1", "kind": "SessionScale", "name": name},
			"triggers":        []any{map[string]any{"type": "external", "metadata": map[string]string{"scalerAddress": "opencode-coordinator.developer:9090", "scalerIndex": "0", "metricName": "opencode_durable_demand"}}},
		},
	}
}

func (b *Bridge) EnsureScaleTarget(ctx context.Context, r session.Root) error {
	name := objectName(r.ID)
	selector := Selector(name)
	scaleTarget, err := b.client.Resource(sessionScaleGVR).Namespace(b.namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		created := &unstructured.Unstructured{Object: scaleTargetObject(name, b.namespace, selector)}
		scaleTarget, err = b.client.Resource(sessionScaleGVR).Namespace(b.namespace).Create(ctx, created, metav1.CreateOptions{})
	}
	if err != nil {
		return err
	}
	currentSelector, found, err := unstructured.NestedString(scaleTarget.Object, "spec", "selector")
	if err != nil || !found || currentSelector != selector {
		return errors.New("scale target selector does not match its root")
	}
	selectorStatus, _, err := unstructured.NestedString(scaleTarget.Object, "status", "selector")
	if err != nil {
		return err
	}
	if selectorStatus != "" && selectorStatus != selector {
		return errors.New("scale target status selector does not match its root")
	}
	if selectorStatus == "" {
		replicas, found, err := unstructured.NestedInt64(scaleTarget.Object, "status", "replicas")
		if err != nil {
			return err
		}
		if !found {
			replicas = 0
		}
		status, _ := json.Marshal(map[string]any{"apiVersion": "sessions.btkostner.network/v1alpha1", "kind": "SessionScale", "metadata": map[string]any{"name": name, "namespace": b.namespace}, "status": map[string]any{"replicas": replicas, "selector": selector}})
		_, err = b.client.Resource(sessionScaleGVR).Namespace(b.namespace).Patch(ctx, name, types.ApplyPatchType, status, metav1.PatchOptions{FieldManager: "opencode-coordinator"}, "status")
		if err != nil {
			return err
		}
	}
	scaledObject := scaledObjectObject(name, b.namespace, b.idleGrace)
	raw, _ := json.Marshal(scaledObject)
	force := true
	_, err = b.client.Resource(scaledObjectGVR).Namespace(b.namespace).Patch(ctx, name, types.ApplyPatchType, raw, metav1.PatchOptions{FieldManager: "opencode-coordinator", Force: &force})
	return err
}

func (b *Bridge) DesiredReplicas(ctx context.Context, r session.Root) (int64, error) {
	obj, err := b.client.Resource(sessionScaleGVR).Namespace(b.namespace).Get(ctx, objectName(r.ID), metav1.GetOptions{})
	if err != nil {
		return 0, err
	}
	return desiredReplicas(obj.Object)
}

func desiredReplicas(obj map[string]any) (int64, error) {
	n, found, err := unstructured.NestedInt64(obj, "spec", "replicas")
	if err != nil {
		return 0, err
	}
	if !found {
		return 0, errors.New("scale target has no desired replicas")
	}
	if n < 0 || n > 1 {
		return 0, fmt.Errorf("scale target has invalid desired replicas %d", n)
	}
	return n, nil
}

func (b *Bridge) ObserveReplicas(ctx context.Context, r session.Root) error {
	name := objectName(r.ID)
	claim, err := b.client.Resource(claimGVR).Namespace(b.namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	sandboxName, _, _ := unstructured.NestedString(claim.Object, "status", "sandbox", "name")
	var sandboxUID types.UID
	if sandboxName != "" {
		sandbox, err := b.client.Resource(sandboxGVR).Namespace(b.namespace).Get(ctx, sandboxName, metav1.GetOptions{})
		if err != nil {
			return err
		}
		sandboxUID = sandbox.GetUID()
	}
	pods, err := b.client.Resource(podGVR).Namespace(b.namespace).List(ctx, metav1.ListOptions{LabelSelector: Selector(name)})
	if err != nil {
		return err
	}
	var n int64
	for _, pod := range pods.Items {
		owned := false
		for _, owner := range pod.GetOwnerReferences() {
			if owner.Controller != nil && *owner.Controller && owner.UID == sandboxUID {
				owned = true
				break
			}
		}
		if owned && pod.GetDeletionTimestamp() == nil && pod.GetLabels()["sandbox.users.io/opencode-session"] == name {
			if ip, _, _ := unstructured.NestedString(pod.Object, "status", "podIP"); ip != "" {
				n++
			}
		}
	}
	obj, err := json.Marshal(map[string]any{"apiVersion": "sessions.btkostner.network/v1alpha1", "kind": "SessionScale", "metadata": map[string]any{"name": name, "namespace": b.namespace}, "status": map[string]any{"replicas": n, "selector": Selector(name)}})
	if err != nil {
		return err
	}
	force := true
	_, err = b.client.Resource(sessionScaleGVR).Namespace(b.namespace).Patch(ctx, name, types.ApplyPatchType, obj, metav1.PatchOptions{FieldManager: "opencode-coordinator", Force: &force}, "status")
	return err
}

func (b *Bridge) EnsureClaim(ctx context.Context, r session.Root) (string, string, error) {
	name := objectName(r.ID)
	obj := map[string]any{
		"apiVersion": "extensions.agents.x-k8s.io/v1beta1",
		"kind":       "SandboxClaim",
		"metadata":   map[string]any{"name": name, "namespace": b.namespace, "labels": map[string]string{"sandbox.users.io/opencode-session": name}},
		"spec": map[string]any{
			"warmPoolRef":           map[string]string{"name": b.pool},
			"additionalPodMetadata": map[string]any{"labels": map[string]string{"sandbox.users.io/opencode-session": name}},
			"env": []any{
				map[string]any{"name": "OPENCODE_PASSWORD", "value": worker.Secret(b.workerPassword, r.ID)},
				map[string]any{"name": "OPENCODE_WORKER_ID", "value": r.ID},
			},
		},
	}
	raw, _ := json.Marshal(obj)
	force := true
	created, err := b.client.Resource(claimGVR).Namespace(b.namespace).Patch(ctx, name, types.ApplyPatchType, raw, metav1.PatchOptions{FieldManager: "opencode-coordinator", Force: &force})
	if err != nil {
		return "", "", err
	}
	sandbox, _, _ := unstructured.NestedFieldNoCopy(created.Object, "status", "sandbox", "name")
	return string(created.GetUID()), fmt.Sprint(sandbox), nil
}

func (b *Bridge) ResolveReadyWorker(ctx context.Context, r session.Root) (string, string, string, string, error) {
	if r.Generation == "" {
		return "", "", r.ClaimUID, "", errors.New("worker generation has not been adopted")
	}
	ip, sandboxName, claimUID, err := b.ResolveWorkerPod(ctx, r)
	if err != nil {
		return "", "", claimUID, "", err
	}
	generation, err := b.nativeReady(ctx, ip, r.ID, r.Generation)
	if err != nil {
		return "", sandboxName, claimUID, "", err
	}
	return ip, sandboxName, claimUID, generation, nil
}

func (b *Bridge) ResolveWorkerPod(ctx context.Context, r session.Root) (string, string, string, error) {
	name := objectName(r.ID)
	claim, err := b.client.Resource(claimGVR).Namespace(b.namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return "", "", "", err
	}
	claimUID := string(claim.GetUID())
	if r.ClaimUID != "" && r.ClaimUID != claimUID {
		return "", "", claimUID, errors.New("claim incarnation changed")
	}
	sandboxName, _, _ := unstructured.NestedString(claim.Object, "status", "sandbox", "name")
	if sandboxName == "" {
		return "", "", claimUID, errors.New("claim has no bound sandbox")
	}
	sandbox, err := b.client.Resource(sandboxGVR).Namespace(b.namespace).Get(ctx, sandboxName, metav1.GetOptions{})
	if err != nil {
		return "", "", claimUID, err
	}
	mode, _, _ := unstructured.NestedString(sandbox.Object, "spec", "operatingMode")
	if mode != "Running" {
		return "", sandboxName, claimUID, errors.New("sandbox is not running")
	}
	pods, err := b.client.Resource(podGVR).Namespace(b.namespace).List(ctx, metav1.ListOptions{LabelSelector: Selector(name)})
	if err != nil {
		return "", "", claimUID, err
	}
	for _, pod := range pods.Items {
		if pod.GetDeletionTimestamp() != nil || pod.GetLabels()["sandbox.users.io/opencode-session"] != name || !podReady(pod.Object) {
			continue
		}
		owned := false
		for _, owner := range pod.GetOwnerReferences() {
			if owner.Controller != nil && *owner.Controller && owner.UID == sandbox.GetUID() {
				owned = true
				break
			}
		}
		if !owned {
			continue
		}
		ip, _, _ := unstructured.NestedString(pod.Object, "status", "podIP")
		if ip != "" {
			return ip, sandboxName, claimUID, nil
		}
	}
	return "", sandboxName, claimUID, errors.New("no ready pod for current claim")
}

func (b *Bridge) BootstrapWorker(ctx context.Context, r session.Root, ip string) (string, error) {
	secret := worker.Secret(b.workerPassword, r.ID)
	initCtx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(initCtx, http.MethodPost, "http://"+net.JoinHostPort(ip, worker.Port)+"/init", strings.NewReader(fmt.Sprintf(`{"id":%q,"source":%q}`, r.ID, r.Source)))
	if err != nil {
		return "", err
	}
	req.SetBasicAuth(worker.Username, secret)
	req.Header.Set("content-type", "application/json")
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return "", fmt.Errorf("worker initialization failed: %s", resp.Status)
	}
	generation := resp.Header.Get(worker.GenerationHeader)
	if generation == "" {
		return "", errors.New("worker initialization returned no generation")
	}
	return generation, nil
}

func (b *Bridge) nativeReady(ctx context.Context, ip, rootID, expected string) (string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "http://"+net.JoinHostPort(ip, worker.Port)+"/readyz", nil)
	if err != nil {
		return "", err
	}
	req.SetBasicAuth(worker.Username, worker.Secret(b.workerPassword, rootID))
	if expected != "" {
		req.Header.Set(worker.GenerationHeader, expected)
	}
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return "", fmt.Errorf("worker native readiness failed: %s", resp.Status)
	}
	generation := resp.Header.Get(worker.GenerationHeader)
	if generation == "" || expected != "" && generation != expected {
		return "", errors.New("worker generation changed")
	}
	return generation, nil
}
func (b *Bridge) SetClaimMode(ctx context.Context, r session.Root, mode string) error {
	if mode != "Running" && mode != "Suspended" {
		return fmt.Errorf("invalid sandbox mode %q", mode)
	}
	current, err := b.sessions.Root(ctx, r.ID)
	if err != nil {
		return err
	}
	if current.State != r.State || current.ClaimUID == "" || current.ClaimUID != r.ClaimUID {
		return errors.New("sandbox transition was fenced by a newer claim or session state")
	}
	claim, err := b.client.Resource(claimGVR).Namespace(b.namespace).Get(ctx, objectName(r.ID), metav1.GetOptions{})
	if err != nil {
		return err
	}
	if string(claim.GetUID()) != r.ClaimUID {
		return errors.New("claim incarnation changed")
	}
	sandboxName, _, _ := unstructured.NestedString(claim.Object, "status", "sandbox", "name")
	if sandboxName == "" {
		return errors.New("claim has no bound sandbox")
	}
	sandbox, err := b.client.Resource(sandboxGVR).Namespace(b.namespace).Get(ctx, sandboxName, metav1.GetOptions{})
	if err != nil {
		return err
	}
	owned := false
	for _, owner := range sandbox.GetOwnerReferences() {
		if owner.Controller != nil && *owner.Controller && owner.UID == claim.GetUID() && owner.Kind == "SandboxClaim" {
			owned = true
			break
		}
	}
	if !owned {
		return errors.New("sandbox is not owned by the current claim")
	}
	spec, _, err := unstructured.NestedMap(sandbox.Object, "spec")
	if err != nil || spec == nil {
		return errors.New("sandbox spec is missing")
	}
	if spec["operatingMode"] == mode {
		return nil
	}
	spec["operatingMode"] = mode
	if err = unstructured.SetNestedMap(sandbox.Object, spec, "spec"); err != nil {
		return err
	}
	_, err = b.client.Resource(sandboxGVR).Namespace(b.namespace).Update(ctx, sandbox, metav1.UpdateOptions{})
	return err
}

func podReady(pod map[string]any) bool {
	conditions, _, _ := unstructured.NestedSlice(pod, "status", "conditions")
	for _, item := range conditions {
		condition, ok := item.(map[string]any)
		if ok && condition["type"] == "Ready" && condition["status"] == "True" {
			return true
		}
	}
	return false
}

// DeleteClaim reports completion only once the API confirms the claim is absent.
func (b *Bridge) DeleteClaim(ctx context.Context, r session.Root) (bool, error) {
	claims := b.client.Resource(claimGVR).Namespace(b.namespace)
	name := objectName(r.ID)
	claim, err := claims.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	uid := claim.GetUID()
	if r.ClaimUID != "" {
		if uid != types.UID(r.ClaimUID) {
			return false, errors.New("claim incarnation changed")
		}
	} else if !claimHasRootID(claim, r.ID) {
		// The coordinator can crash after applying the claim but before recording
		// its UID. A name prefix alone is not sufficient evidence of ownership.
		return false, errors.New("unrecorded claim does not identify this root")
	}
	if claim.GetDeletionTimestamp() != nil {
		return false, nil
	}
	version := claim.GetResourceVersion()
	foreground := metav1.DeletePropagationForeground
	options := metav1.DeleteOptions{PropagationPolicy: &foreground, Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &version}}
	if err = claims.Delete(ctx, name, options); err != nil && !apierrors.IsNotFound(err) {
		return false, err
	}
	return false, nil
}

func claimHasRootID(claim *unstructured.Unstructured, id string) bool {
	field, _, _ := unstructured.NestedFieldNoCopy(claim.Object, "spec", "env")
	env, _ := field.([]any)
	for _, entry := range env {
		variable, _ := entry.(map[string]any)
		if variable["name"] == "OPENCODE_WORKER_ID" && variable["value"] == id {
			return true
		}
	}
	return false
}

func (b *Bridge) DeleteScaleTarget(ctx context.Context, r session.Root) error {
	name := objectName(r.ID)
	for _, resource := range []schema.GroupVersionResource{scaledObjectGVR, sessionScaleGVR} {
		obj, err := b.client.Resource(resource).Namespace(b.namespace).Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return err
		}
		uid := obj.GetUID()
		version := obj.GetResourceVersion()
		options := metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &version}}
		if err = b.client.Resource(resource).Namespace(b.namespace).Delete(ctx, name, options); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		return errors.New("scale target cleanup is pending")
	}
	return nil
}
