package gateway

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/memory"
)

// onwrite_test.go pins the OnWrite hook (design 1412-02 §5.5 dirty): the
// service wires it to the knowledge projection's MarkScopeDirty so the
// derived KB reports stale immediately after a memory write. The hook must
// fire once per successful write and never on a failed one.

func TestOnWriteHookFiresOnMemoryWrites(t *testing.T) {
	var got []string
	backend := &stubBackend{}
	gw, err := New(Config{
		Backend: backend, Registry: allowedRegistry(), Meta: &fakeOutbox{},
		BearerToken: testBearer, ClaimsSecret: testSecret,
		Now:     func() time.Time { return testNow },
		OnWrite: func(a memory.Anchor) { got = append(got, a.String()) },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// entry create on the worker's own agent anchor
	rec := serve(t, gw, http.MethodPost, Prefix+"/anchors/"+agentAnchor+"/entries",
		`{"content_type":"fact","text":"hello"}`, workerActor(), true)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d (%s)", rec.Code, rec.Body.String())
	}
	if len(got) != 1 || got[0] != agentAnchor {
		t.Fatalf("after create onWrite = %v", got)
	}

	// entry replace / forget / restore on the human's own anchor
	rec = serveWithHeaders(t, gw, http.MethodPut, Prefix+"/anchors/"+humanAnchor+"/entries/e1",
		`{"text":"b"}`, humanActor(), true, map[string]string{"If-Match": "1"})
	if rec.Code != http.StatusOK {
		t.Fatalf("replace = %d (%s)", rec.Code, rec.Body.String())
	}
	if len(got) != 2 || got[1] != humanAnchor {
		t.Fatalf("after replace onWrite = %v", got)
	}
	rec = serveWithHeaders(t, gw, http.MethodDelete, Prefix+"/anchors/"+humanAnchor+"/entries/e1",
		"", humanActor(), true, map[string]string{"If-Match": "2"})
	if rec.Code != http.StatusNoContent {
		t.Fatalf("forget = %d (%s)", rec.Code, rec.Body.String())
	}
	if len(got) != 3 || got[2] != humanAnchor {
		t.Fatalf("after forget onWrite = %v", got)
	}
	rec = serveWithHeaders(t, gw, http.MethodPost, Prefix+"/anchors/"+humanAnchor+"/entries/e1/restore",
		"", humanActor(), true, map[string]string{"If-Match": "3"})
	if rec.Code != http.StatusOK {
		t.Fatalf("restore = %d (%s)", rec.Code, rec.Body.String())
	}
	if len(got) != 4 || got[3] != humanAnchor {
		t.Fatalf("after restore onWrite = %v", got)
	}

	// contribution on the worker's own agent anchor
	rec = serveWithHeaders(t, gw, http.MethodPost, Prefix+"/anchors/"+agentAnchor+"/contributions",
		`{"content":"note"}`, workerActor(), true, nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("contribute = %d (%s)", rec.Code, rec.Body.String())
	}
	if len(got) != 5 || got[4] != agentAnchor {
		t.Fatalf("after contribute onWrite = %v", got)
	}

	// promotion on the team anchor (manager actor; source exists in scope)
	backend.source = memory.Source{
		SourceID: "contrib-abc", Content: "x", Position: 1,
		ContentDigest: "sha256:" + strings.Repeat("ab", 32),
	}
	rec = serveWithHeaders(t, gw, http.MethodPost, Prefix+"/anchors/"+teamAnchor+"/promote",
		`{"source_ref":"contrib-abc","rationale":"ok"}`, managerActor(), true, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("promote = %d (%s)", rec.Code, rec.Body.String())
	}
	if len(got) != 6 || got[5] != teamAnchor {
		t.Fatalf("after promote onWrite = %v", got)
	}
}

func TestOnWriteHookNotCalledOnFailedWrite(t *testing.T) {
	var got []string
	backend := &stubBackend{createErr: errors.New("boom")}
	gw, err := New(Config{
		Backend: backend, Registry: allowedRegistry(), Meta: &fakeOutbox{},
		BearerToken: testBearer, ClaimsSecret: testSecret,
		Now:     func() time.Time { return testNow },
		OnWrite: func(a memory.Anchor) { got = append(got, a.String()) },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	rec := serve(t, gw, http.MethodPost, Prefix+"/anchors/"+agentAnchor+"/entries",
		`{"content_type":"fact","text":"hello"}`, workerActor(), true)
	if rec.Code == http.StatusCreated {
		t.Fatalf("create unexpectedly succeeded: %s", rec.Body.String())
	}
	if len(got) != 0 {
		t.Fatalf("OnWrite fired on a failed write: %v", got)
	}
}
