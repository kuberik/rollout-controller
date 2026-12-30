package producer

import (
	"reflect"
	"testing"
)

func TestMetadataCopiesAndSkipsBookkeeping(t *testing.T) {
	in := map[string]string{"app": "api", "kustomize.toolkit.fluxcd.io/name": "x", "app.kubernetes.io/managed-by": "Helm"}
	ann := map[string]string{
		"kubectl.kubernetes.io/last-applied-configuration": "{}",
		"kustomize.toolkit.fluxcd.io/checksum":             "abc",
		"meta.helm.sh/release-name":                        "r",
		"argocd.argoproj.io/sync-wave":                     "1",
		"note":                                             "keep",
	}
	l, a := Metadata(in, ann)
	if !reflect.DeepEqual(l, map[string]string{"app": "api"}) {
		t.Fatalf("labels: %v", l)
	}
	if !reflect.DeepEqual(a, map[string]string{"note": "keep"}) {
		t.Fatalf("annotations: %v", a)
	}
	l["app"] = "changed"
	if in["app"] != "api" {
		t.Fatal("input mutated")
	}
	l, a = Metadata(nil, nil)
	if l == nil || a == nil {
		t.Fatal("nil maps")
	}
}
