package platform

import (
	"fmt"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func unstructuredNested(o map[string]any, fields ...string) (any, bool, error) {
	return unstructured.NestedFieldNoCopy(o, fields...)
}
func unstructuredSet(o map[string]any, v any, fields ...string) error {
	return unstructured.SetNestedField(o, v, fields...)
}
func Selector(name string) string { return fmt.Sprintf("sandbox.users.io/opencode-session=%s", name) }

var _ = schema.GroupVersionResource{}
