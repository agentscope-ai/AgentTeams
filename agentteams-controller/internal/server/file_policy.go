package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"

	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/taskblob"
)

const filePolicyKey = "control/settings/task-file-policy.json"

type taskFilePolicy struct {
	MaxBytes     int64  `json:"maxBytes"`
	DefaultBytes int64  `json:"defaultBytes"`
	Revision     string `json:"revision"`
	Overridden   bool   `json:"overridden"`
}

// Read once per operation. A zero stored value restores the deployment setting.
func filePolicy(ctx context.Context, store oss.StorageClient) (taskFilePolicy, error) {
	base, err := taskblob.ParsePolicy(os.Getenv("AGENTTEAMS_FILE_MAX_SIZE"))
	if err != nil {
		return taskFilePolicy{}, err
	}
	p := taskFilePolicy{MaxBytes: base.MaxBytes, DefaultBytes: base.MaxBytes, Revision: "default"}
	if store == nil {
		return p, nil
	}
	data, err := store.GetObject(ctx, filePolicyKey)
	if errors.Is(err, os.ErrNotExist) {
		return p, nil
	}
	var saved struct {
		MaxBytes *int64 `json:"maxBytes"`
	}
	if err != nil || json.Unmarshal(data, &saved) != nil || saved.MaxBytes == nil || *saved.MaxBytes < 0 || *saved.MaxBytes > taskblob.MaxSinglePut {
		return p, errors.New("task file policy unavailable")
	}
	p.Revision = contentETag(data)
	if *saved.MaxBytes != 0 {
		p.MaxBytes = *saved.MaxBytes
		p.Overridden = true
	}
	return p, nil
}

func filePolicyHandler(store oss.StorageClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		caller := authpkg.CallerFromContext(r.Context())
		admin := caller != nil && caller.Role == authpkg.RoleAdmin
		if r.Method == http.MethodPut && !admin {
			writeError(w, 403, "administrator access required")
			return
		}
		p, err := filePolicy(r.Context(), store)
		if err != nil {
			writeError(w, 503, err.Error())
			return
		}
		if r.Method == http.MethodPut {
			var input struct {
				MaxBytes *int64 `json:"maxBytes"`
				Revision string `json:"revision"`
				Reset    bool   `json:"reset"`
			}
			dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
			dec.DisallowUnknownFields()
			if dec.Decode(&input) != nil || dec.Decode(new(any)) != io.EOF || input.Reset == (input.MaxBytes != nil) || input.MaxBytes != nil && (*input.MaxBytes < 1 || *input.MaxBytes > taskblob.MaxSinglePut) {
				writeError(w, 400, "invalid task file policy")
				return
			}
			if input.Revision != p.Revision {
				writeError(w, 409, "task file policy changed")
				return
			}
			next := taskblob.Policy{}
			if !input.Reset {
				next.MaxBytes = *input.MaxBytes
			}
			b, _ := json.Marshal(next)
			if store == nil {
				writeError(w, 503, "storage unavailable")
				return
			}
			if p.Revision == "default" {
				err = store.PutObjectIfAbsent(r.Context(), filePolicyKey, b)
			} else if strict, ok := store.(conditionalWriter); ok {
				err = strict.PutObjectIfMatchStrict(r.Context(), filePolicyKey, b, p.Revision)
			} else {
				err = oss.ErrConditionalUnsupported
			}
			if errors.Is(err, oss.ErrPreconditionFailed) {
				writeError(w, 409, "task file policy changed")
				return
			}
			if err != nil {
				writeError(w, 503, "task file policy write failed")
				return
			}
			p.Revision = contentETag(b)
			p.Overridden = !input.Reset
			p.MaxBytes = p.DefaultBytes
			if p.Overridden {
				p.MaxBytes = next.MaxBytes
			}
		}
		if !admin {
			httputil.WriteJSON(w, 200, taskblob.Policy{MaxBytes: p.MaxBytes})
			return
		}
		httputil.WriteJSON(w, 200, p)
	}
}
