package gateway

import "testing"

func TestPairingUsesConfiguredPublicOriginHost(t *testing.T) {
	host, err := originHost("https://opencode-pilot.btkostner.network")
	if err != nil {
		t.Fatal(err)
	}
	if host != "opencode-pilot.btkostner.network" {
		t.Fatalf("pairing host = %q", host)
	}
	if host == "opencode-coordinator.developer" || host == "opencode-front.developer" {
		t.Fatalf("pairing exposed an internal service: %q", host)
	}
}
func TestPublicOriginMustNotHavePath(t *testing.T) {
	if _, err := originHost("https://opencode-pilot.btkostner.network/internal"); err == nil {
		t.Fatal("origin with path was accepted")
	}
}
