package resources

import (
	"encoding/json"
	"testing"
	"time"
)

func TestWorkerDocumentRoundTrip(t *testing.T) {
	state := "Running"
	w := &Worker{
		Name: "w1", WorkerName: "w1-runtime", WorkerUID: "uid-1",
		Model: "m1", Runtime: "qwenpaw", ContainerManaged: true, DesiredState: state,
		ObservedPhase: "Running", MatrixUserID: "@w1:mtx", RoomID: "!r1:mtx",
		Env: map[string]string{"K": "V"}, Skills: []string{"s1"},
	}
	raw, err := w.Document()
	if err != nil {
		t.Fatal(err)
	}
	var doc workerDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode document: %v", err)
	}
	if doc.Metadata.Name != "w1" || doc.Spec.Model != "m1" || doc.Spec.Runtime != "qwenpaw" || doc.Status.Phase != "Running" {
		t.Fatalf("document fields wrong: %+v", doc)
	}
	if doc.Metadata.Annotations[WorkerIDAnnotation] != "uid-1" {
		t.Fatalf("worker-id annotation missing: %+v", doc.Metadata.Annotations)
	}
	// Reverse mapping recovers the same row fields.
	now := time.Now().UTC()
	back, err := workerFromDocument("w1", &doc, now)
	if err != nil {
		t.Fatal(err)
	}
	if back.Model != "m1" || back.Runtime != "qwenpaw" || !back.ContainerManaged || back.DesiredState != "Running" || back.ObservedPhase != "Running" || back.MatrixUserID != "@w1:mtx" {
		t.Fatalf("round-trip mismatch: %+v", back)
	}
}
