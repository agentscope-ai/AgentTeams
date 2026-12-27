package server

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/agentconfig"
	authpkg "github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/auth"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/httputil"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/matrix"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const promptOriginMaxAge = time.Minute

var errPromptOriginDenied = errors.New("prompt delegation unavailable")
var errPromptOriginUsed = errors.New("prompt delegation has already been used")

type promptRoomEvents interface {
	GetRoomEvent(ctx context.Context, roomID, eventID, token string) (matrix.RoomEvent, error)
}

type promptOriginVerifier struct {
	key    ed25519.PublicKey
	events promptRoomEvents
	token  func(context.Context, string, string) (string, error)
}

type promptOriginClaims struct {
	agentconfig.PromptOriginRequest
	SourceEventID string `json:"sourceEventId"`
	Leader        string `json:"leader"`
	Nonce         string `json:"nonce"`
	IssuedAt      int64  `json:"issuedAt"`
	ExpiresAt     int64  `json:"expiresAt"`
}

func newPromptOriginVerifier(encodedKey string, events promptRoomEvents, token func(context.Context, string, string) (string, error)) promptOriginVerifier {
	raw, err := base64.RawURLEncoding.DecodeString(encodedKey)
	if err != nil || len(raw) != ed25519.PublicKeySize || events == nil || token == nil {
		return promptOriginVerifier{}
	}
	return promptOriginVerifier{key: ed25519.PublicKey(raw), events: events, token: token}
}

// Read context only from an authenticated relay claim. The relay retains its
// signing key outside the model shell and generates claims for the current turn.
func (v promptOriginVerifier) verify(header, method, actor, target string) *promptOriginClaims {
	if len(v.key) != ed25519.PublicKeySize || len(header) > 4096 {
		return nil
	}
	body, sig, ok := strings.Cut(header, ".")
	if !ok {
		return nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(body)
	signature, sigErr := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || sigErr != nil || !ed25519.Verify(v.key, []byte(body), signature) {
		return nil
	}
	var claims promptOriginClaims
	if err := json.Unmarshal(raw, &claims); err != nil {
		return nil
	}
	nonce, err := base64.RawURLEncoding.DecodeString(claims.Nonce)
	now := time.Now()
	issued, expires := time.Unix(claims.IssuedAt, 0), time.Unix(claims.ExpiresAt, 0)
	if err != nil || len(nonce) != 16 || claims.Leader != actor || claims.Target != target || claims.Method != method ||
		!strings.HasPrefix(claims.SourceEventID, "$") || len(claims.SourceEventID) > 512 ||
		issued.After(now) || !expires.After(now) || expires.Sub(issued) > promptOriginMaxAge {
		return nil
	}
	switch method {
	case http.MethodGet:
		if claims.ETag != "" || claims.ContentSHA256 != "" {
			return nil
		}
	case http.MethodPut:
		digest, err := hex.DecodeString(claims.ContentSHA256)
		if err != nil || len(digest) != sha256.Size || claims.ETag == "" {
			return nil
		}
	default:
		return nil
	}
	return &claims
}

func (c promptOriginClaims) matches(content, tag string) bool {
	return c.ETag == tag && c.ContentSHA256 == fmt.Sprintf("%x", sha256.Sum256([]byte(content)))
}

func (h *ResourceHandler) promptOriginHuman(ctx context.Context, caller *authpkg.CallerIdentity, claims *promptOriginClaims) (*v1beta1.Human, string, error) {
	reader := h.serviceFirstReader()
	team, _, _, err := findTeamMember(ctx, reader, h.namespace, claims.Target)
	if err != nil {
		return nil, "", err
	}
	if team == nil || h.referenceOutOfScope(team.Labels) || !team.DeletionTimestamp.IsZero() ||
		!caller.TeamMatches(team.Name) || !team.Spec.AllowsLeaderPromptEdit(caller.Username, claims.Target) || team.Status.TeamRoomID == "" {
		return nil, "", errPromptOriginDenied
	}
	room := team.Status.TeamRoomID
	token, err := h.promptOrigin.token(ctx, "worker", caller.Username)
	if err != nil || token == "" {
		return nil, "", errPromptOriginDenied
	}
	event, err := h.promptOrigin.events.GetRoomEvent(ctx, room, claims.SourceEventID, token)
	if err != nil || event.EventID != claims.SourceEventID || event.RoomID != room || event.Type != "m.room.message" ||
		event.Content.MessageType != "m.text" || !strings.HasPrefix(event.Sender, "@") {
		return nil, "", errPromptOriginDenied
	}
	var relation struct {
		Type string `json:"rel_type"`
	}
	if len(event.Content.Relation) != 0 && (json.Unmarshal(event.Content.Relation, &relation) != nil || relation.Type == "m.replace") {
		return nil, "", errPromptOriginDenied
	}
	var humans v1beta1.HumanList
	if err := reader.List(ctx, &humans, client.InNamespace(h.namespace)); err != nil {
		return nil, "", err
	}
	var origin *v1beta1.Human
	for i := range humans.Items {
		human := &humans.Items[i]
		if !h.referenceOutOfScope(human.Labels) && human.Status.MatrixUserID == event.Sender {
			if origin != nil {
				return nil, "", errPromptOriginDenied
			}
			origin = human
		}
	}
	team, _, _, err = findTeamMember(ctx, reader, h.namespace, claims.Target)
	if err != nil {
		return nil, "", err
	}
	if team == nil || h.referenceOutOfScope(team.Labels) || team.Status.TeamRoomID != room ||
		!leaderPromptEditAllowed(team, caller, claims.Target, origin, event.Sender) || time.Now().Unix() >= claims.ExpiresAt {
		return nil, "", errPromptOriginDenied
	}
	return origin, team.Name, nil
}

func (h *ResourceHandler) consumePromptOrigin(ctx context.Context, claims *promptOriginClaims) error {
	if time.Now().Unix() >= claims.ExpiresAt {
		return errPromptOriginDenied
	}
	strict, ok := h.oss.(interface {
		PutObjectIfNoneMatchStrict(context.Context, string, []byte) error
	})
	if !ok {
		return oss.ErrConditionalUnsupported
	}
	key := fmt.Sprintf("audit/prompt-origin/%x.json", sha256.Sum256([]byte(claims.Nonce)))
	receipt, err := json.Marshal(claims)
	if err != nil {
		return err
	}
	err = strict.PutObjectIfNoneMatchStrict(ctx, key, receipt)
	if errors.Is(err, oss.ErrPreconditionFailed) {
		return errPromptOriginUsed
	}
	return err
}

func writePromptOriginError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errPromptOriginDenied):
		httputil.WriteError(w, http.StatusNotFound, "prompt delegation unavailable")
	case errors.Is(err, errPromptOriginUsed):
		httputil.WriteError(w, http.StatusConflict, "prompt delegation has already been used")
	default:
		writePromptError(w, err)
	}
}
