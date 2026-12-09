package gateway

import (
	"net/http/httptest"
	"testing"
)

func TestDirectorySelectorsRejectDisagreement(t *testing.T) {
	r := httptest.NewRequest("GET", "/api/fs/read?location%5Bdirectory%5D=%2Fwork%2Fa", nil)
	r.Header.Set("X-OpenCode-Directory", "/work/b")
	if _, err := directoryOf(r); err == nil {
		t.Fatal("directory/header disagreement was admitted")
	}
}
func TestDirectorySelectorsNormalizeEquivalentPaths(t *testing.T) {
	r := httptest.NewRequest("GET", "/api/fs/read?location%5Bdirectory%5D=%2Fwork%2Fa%2F.", nil)
	r.Header.Set("X-OpenCode-Directory", "/work/a")
	got, err := directoryOf(r)
	if err != nil || got != "/work/a" {
		t.Fatalf("directoryOf() = %q, %v", got, err)
	}
}
func TestDirectorySelectorsRejectRelativePath(t *testing.T) {
	r := httptest.NewRequest("GET", "/api/fs/read?directory=relative", nil)
	if _, err := directoryOf(r); err == nil {
		t.Fatal("relative directory was admitted")
	}
}
func TestWorkerGenerationFenceRejectsReplacement(t *testing.T) {
	if !generationMatches("", "pod-current") {
		t.Fatal("new root was fenced before its first worker was recorded")
	}
	if !generationMatches("pod-current", "pod-current") {
		t.Fatal("current worker was fenced")
	}
	if generationMatches("pod-old", "pod-current") {
		t.Fatal("replacement worker bypassed the persisted generation fence")
	}
}
