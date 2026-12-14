package notify

import "testing"

func TestSignalCatalogAndMapping(t *testing.T) {
	if len(Catalog()) != 14 {
		t.Fatalf("catalog = %d, want 14", len(Catalog()))
	}
	for kind, sig := range eventKinds {
		if !ValidSignal(sig) {
			t.Fatalf("%s maps to signal outside the catalog: %+v", kind, sig)
		}
	}
	if _, ok := MapEvent("no.such.kind"); ok {
		t.Fatal("unknown kind mapped")
	}
	if sig, ok := MapEvent("task.submit"); !ok || sig.Type != "SIG-COMPLETE" {
		t.Fatalf("task.submit = %+v %v", sig, ok)
	}
}
