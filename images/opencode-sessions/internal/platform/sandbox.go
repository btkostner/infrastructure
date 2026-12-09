package platform

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/btkostner/infrastructure/images/opencode-sessions/internal/session"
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
}

func NewBridge(c dynamic.Interface, store *session.Store, namespace, pool, password string) *Bridge {
	return &Bridge{client: c, namespace: namespace, pool: pool, sessions: store, workerPassword: password}
}

func objectName(root string) string { return "oc-" + root[:24] }

func (b *Bridge) EnsureScaleTarget(ctx context.Context, r session.Root) error {
	name := objectName(r.ID)
	selector := Selector(name)
	obj := map[string]any{
		"apiVersion": "sessions.btkostner.network/v1alpha1",
		"kind":       "SessionScale",
		"metadata":   map[string]any{"name": name, "namespace": b.namespace},
		"spec":       map[string]any{"replicas": int64(0), "selector": selector},
	}
	raw, _ := json.Marshal(obj)
	force := true
	_, err := b.client.Resource(sessionScaleGVR).Namespace(b.namespace).Patch(ctx, name, types.ApplyPatchType, raw, metav1.PatchOptions{FieldManager: "opencode-coordinator", Force: &force})
	if err != nil {
		return err
	}
	statusBody, _ := json.Marshal(map[string]any{"apiVersion": "sessions.btkostner.network/v1alpha1", "kind": "SessionScale", "metadata": map[string]any{"name": name, "namespace": b.namespace}, "status": map[string]any{"replicas": int64(0), "selector": selector}})
	_, err = b.client.Resource(sessionScaleGVR).Namespace(b.namespace).Patch(ctx, name, types.ApplyPatchType, statusBody, metav1.PatchOptions{FieldManager: "opencode-coordinator", Force: &force}, "status")
	if err != nil {
		return err
	}
	scaledObject := map[string]any{
		"apiVersion": "keda.sh/v1alpha1",
		"kind":       "ScaledObject",
		"metadata":   map[string]any{"name": name, "namespace": b.namespace},
		"spec": map[string]any{
			"scaleTargetRef": map[string]any{"apiVersion": "sessions.btkostner.network/v1alpha1", "kind": "SessionScale", "name": name},
			"triggers":       []any{map[string]any{"type": "external", "metadata": map[string]string{"scalerAddress": "opencode-coordinator.developer:9090", "scalerIndex": "0", "metricName": "opencode_durable_demand"}}},
		},
	}
	raw, _ = json.Marshal(scaledObject)
	_, err = b.client.Resource(scaledObjectGVR).Namespace(b.namespace).Patch(ctx, name, types.ApplyPatchType, raw, metav1.PatchOptions{FieldManager: "opencode-coordinator", Force: &force})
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
				map[string]any{"name": "OPENCODE_PASSWORD", "value": b.workerPasswordFor(r.ID)},
				map[string]any{"name": "OPENCODE_WORKER_ID", "value": name},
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
	name := objectName(r.ID)
	claim, err := b.client.Resource(claimGVR).Namespace(b.namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return "", "", "", "", err
	}
	claimUID := string(claim.GetUID())
	sandboxName, _, _ := unstructured.NestedString(claim.Object, "status", "sandbox", "name")
	if sandboxName == "" {
		return "", "", claimUID, "", errors.New("claim has no bound sandbox")
	}
	sandbox, err := b.client.Resource(sandboxGVR).Namespace(b.namespace).Get(ctx, sandboxName, metav1.GetOptions{})
	if err != nil {
		return "", "", claimUID, "", err
	}
	mode, _, _ := unstructured.NestedString(sandbox.Object, "spec", "operatingMode")
	if mode != "Running" {
		return "", "", claimUID, "", errors.New("sandbox is not running")
	}
	pods, err := b.client.Resource(podGVR).Namespace(b.namespace).List(ctx, metav1.ListOptions{LabelSelector: Selector(name)})
	if err != nil {
		return "", "", claimUID, "", err
	}
	for _, pod := range pods.Items {
		ready, _, _ := unstructured.NestedSlice(pod.Object, "status", "conditions")
		podReady := false
		for _, item := range ready {
			condition, ok := item.(map[string]any)
			if ok && condition["type"] == "Ready" && condition["status"] == "True" {
				podReady = true
				break
			}
		}
		if pod.GetDeletionTimestamp() == nil && pod.GetLabels()["sandbox.users.io/opencode-session"] == name && podReady {
			ip, _, _ := unstructured.NestedString(pod.Object, "status", "podIP")
			if ip != "" {
				return ip, sandboxName, claimUID, string(pod.GetUID()), nil
			}
		}
	}
	return "", "", claimUID, "", errors.New("no ready pod for current claim")
}

func (b *Bridge) SetOperatingMode(ctx context.Context, r session.Root, mode string) error {
	if mode != "Running" && mode != "Suspended" {
		return fmt.Errorf("invalid sandbox mode %q", mode)
	}
	wantState := "active"
	if mode == "Suspended" {
		wantState = "suspending"
	}
	current, err := b.sessions.Root(ctx, r.ID)
	if err != nil {
		return err
	}
	if current.State != wantState || current.ClaimUID != r.ClaimUID || current.SandboxUID != r.SandboxUID {
		return errors.New("sandbox transition was fenced by a newer session state")
	}
	if r.SandboxUID == "" {
		return errors.New("missing fenced sandbox identity")
	}
	sandbox, err := b.client.Resource(sandboxGVR).Namespace(b.namespace).Get(ctx, r.SandboxUID, metav1.GetOptions{})
	if err != nil {
		return err
	}
	claim, err := b.client.Resource(claimGVR).Namespace(b.namespace).Get(ctx, objectName(r.ID), metav1.GetOptions{})
	if err != nil {
		return err
	}
	if r.ClaimUID != "" && string(claim.GetUID()) != r.ClaimUID {
		return errors.New("claim incarnation changed")
	}
	spec, _, err := unstructured.NestedMap(sandbox.Object, "spec")
	if err != nil || spec == nil {
		return errors.New("sandbox spec is missing")
	}
	spec["operatingMode"] = mode
	if err = unstructured.SetNestedMap(sandbox.Object, spec, "spec"); err != nil {
		return err
	}
	_, err = b.client.Resource(sandboxGVR).Namespace(b.namespace).Update(ctx, sandbox, metav1.UpdateOptions{})
	return err
}

func (b *Bridge) DeleteClaim(ctx context.Context, r session.Root) error {
	if r.ClaimUID == "" {
		return nil
	}
	name := objectName(r.ID)
	claim, err := b.client.Resource(claimGVR).Namespace(b.namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	uid := types.UID(r.ClaimUID)
	if string(claim.GetUID()) != r.ClaimUID {
		return errors.New("claim incarnation changed")
	}
	version := claim.GetResourceVersion()
	foreground := metav1.DeletePropagationForeground
	options := metav1.DeleteOptions{PropagationPolicy: &foreground, Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &version}}
	if err = b.client.Resource(claimGVR).Namespace(b.namespace).Delete(ctx, name, options); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return errors.New("claim cleanup is pending")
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

func (b *Bridge) workerPasswordFor(id string) string { return b.workerPassword + "-" + id }
