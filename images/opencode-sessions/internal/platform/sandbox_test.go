package platform

import "testing"

func TestScaleTargetDoesNotOwnReplicasAndKeepsPilotCooldown(t *testing.T) {
	scale := scaleTargetObject("oc-root", "developer", Selector("oc-root"))
	spec := scale["spec"].(map[string]any)
	if _, managed := spec["replicas"]; managed {
		t.Fatal("coordinator scale target must leave spec.replicas to KEDA")
	}

	scaledObject := scaledObjectObject("oc-root", "developer")
	scaledSpec := scaledObject["spec"].(map[string]any)
	if scaledSpec["maxReplicaCount"] != 1 {
		t.Fatalf("maxReplicaCount = %v, want 1", scaledSpec["maxReplicaCount"])
	}
	if scaledSpec["cooldownPeriod"] != 120 {
		t.Fatalf("pilot cooldownPeriod = %v, want 120 seconds", scaledSpec["cooldownPeriod"])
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
