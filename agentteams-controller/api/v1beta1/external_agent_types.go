package v1beta1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	runtime "k8s.io/apimachinery/pkg/runtime"
)

// ExternalAgent roles and join-code states (#1681 Phase 1: externally
// managed agents join a team through a one-time join code; the agent
// runtime runs on the operator's own machine, never as a controller-
// managed container).
const (
	ExternalAgentTypeExternal = "external"

	ExternalAgentRoleWorker = "worker"
	// ExternalAgentRoleAssistant is the owner's secretary slot. Unlike a
	// worker it is owned by a Human (not a Team) and its team scope follows
	// the owner; see docs/design/external-agent-team-auth.md.
	ExternalAgentRoleAssistant = "assistant"

	JoinCodeStateIssued   = "ISSUED"
	JoinCodeStateConsumed = "CONSUMED"
	JoinCodeStateExpired  = "EXPIRED"
	JoinCodeStateRevoked  = "REVOKED"

	ExternalAgentStatusUnbound = "unbound"
	ExternalAgentStatusBound   = "bound"
	ExternalAgentStatusRevoked = "revoked"

	// ExternalAgentMaxJoinCodes bounds simultaneously valid join codes per
	// agent (#1681 contract C-2).
	ExternalAgentMaxJoinCodes = 5
)

// JoinCode is a one-time join credential for an ExternalAgent. Only the
// SHA-256 hash is persisted; the plaintext is returned exactly once at
// issuance and never stored.
type JoinCode struct {
	CodeID     string `json:"codeId"`
	CodeHash   string `json:"codeHash"`
	State      string `json:"state"`
	TTLHours   int    `json:"ttlHours"`
	CreatedAt  string `json:"createdAt"`
	ExpiresAt  string `json:"expiresAt"`
	ConsumedAt string `json:"consumedAt,omitempty"`
	RevokedAt  string `json:"revokedAt,omitempty"`
	// ConsumedBy records the Matrix user ID that redeemed the code.
	ConsumedBy string `json:"consumedBy,omitempty"`
}

// ExternalAgentSpec declares an externally managed agent identity.
type ExternalAgentSpec struct {
	// Name is the globally unique agent name and the K8s object name.
	Name string `json:"name"`
	// Type is always "external" (distinguishes this CR from managed runtimes).
	Type string `json:"type"`
	// Runtime is the agent harness the operator runs locally (e.g. qwenpaw).
	Runtime string `json:"runtime,omitempty"`
	// Team is the authoritative team binding for role=worker: the worker is
	// a member of that Team (it must also be listed in the Team's
	// spec.externalAgentMembers roster) and its team/task scope comes from
	// the Team, not from ownerHuman. For role=assistant it is only an
	// optional legacy room-join hint; an assistant's teams are the owner
	// Human's current accessible teams (narrowed by delegatedTeams).
	Team string `json:"team,omitempty"`
	// Role is required when the agent is created through the controller API:
	// "worker" (team-owned external worker) or "assistant" (the owner's
	// secretary). There is no default. Both are worker-capable execution
	// identities that never approve/review or manage members/credentials.
	// Legacy CRs with an empty role keep the worker interpretation.
	Role string `json:"role,omitempty"`
	// DelegatedTeams optionally narrows the team scope inherited from the
	// owner. Every entry must be one of the owner's accessible teams. Empty
	// delegates the owner's full accessible team set; effective scope is
	// always intersected with the owner's current accessible teams at
	// authentication time (fail closed when the owner loses a team).
	// +kubebuilder:validation:MaxItems=64
	DelegatedTeams []string `json:"delegatedTeams,omitempty"`
	// OwnerHuman is the Human CR that owns an assistant. It is required for
	// role=assistant and is the source of the assistant's team scope. For
	// role=worker it is optional (registrant/audit metadata only) and never
	// grants the worker the owner's teams or projects.
	// +kubebuilder:validation:MinLength=1
	OwnerHuman string `json:"ownerHuman,omitempty"`
	// MatrixHandle is the Matrix user localpart registered at exchange time
	// (defaults to Name when empty).
	MatrixHandle string     `json:"matrixHandle,omitempty"`
	DisplayName  string     `json:"displayName,omitempty"`
	JoinCodes    []JoinCode `json:"joinCodes,omitempty"`
}

// ExternalAgentStatus tracks the binding lifecycle of an ExternalAgent.
type ExternalAgentStatus struct {
	Status       string `json:"status,omitempty"`
	MatrixUserID string `json:"matrixUserId,omitempty"`
	// BindingTokenHash is the SHA-256 hex of the issued opaque binding token.
	BindingTokenHash string `json:"bindingTokenHash,omitempty"`
	BoundAt          string `json:"boundAt,omitempty"`
	LastSeenAt       string `json:"lastSeenAt,omitempty"`
	BindingExpiresAt string `json:"bindingExpiresAt,omitempty"`
	// RoomIDs are the Matrix rooms the agent was joined into at exchange.
	RoomIDs []string `json:"roomIds,omitempty"`
	// ExchangeCodeID and ExchangeStartedAt mark an in-flight join exchange.
	// They are cleared when the exchange succeeds or rolls back; a stale
	// claim expires after a bounded window so a crashed request cannot block
	// the agent forever.
	ExchangeCodeID    string `json:"exchangeCodeId,omitempty"`
	ExchangeStartedAt string `json:"exchangeStartedAt,omitempty"`
}

// ExternalAgent is a locally hosted agent identity managed through join
// codes. It is never materialized as a container by the controller.
type ExternalAgent struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ExternalAgentSpec   `json:"spec"`
	Status ExternalAgentStatus `json:"status,omitempty"`
}

// ExternalAgentList is a list of ExternalAgent objects.
type ExternalAgentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ExternalAgent `json:"items"`
}

// EffectiveRole returns the normalized voice slot. "assistant" is the
// owner's secretary; everything else (including unset legacy CRs) is the
// worker interpretation. New objects must set a role at creation time; the
// API validates that. Both slots are worker-capable execution identities.
func (s ExternalAgentSpec) EffectiveRole() string {
	if s.Role == ExternalAgentRoleAssistant {
		return ExternalAgentRoleAssistant
	}
	return ExternalAgentRoleWorker
}

// IsWorkerCapable reports whether this voice slot can execute tasks. Both
// worker and assistant do: the assistant/secretary is an external worker
// with owner attribution, never an approval authority.
func (s ExternalAgentSpec) IsWorkerCapable() bool {
	r := s.EffectiveRole()
	return r == ExternalAgentRoleWorker || r == ExternalAgentRoleAssistant
}

// DeepCopyInto copies JoinCode fields (all value types).
func (in *JoinCode) DeepCopyInto(out *JoinCode) {
	*out = *in
}

// DeepCopy returns a copy of JoinCode.
func (in *JoinCode) DeepCopy() *JoinCode {
	if in == nil {
		return nil
	}
	out := new(JoinCode)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyInto copies ExternalAgentSpec including the JoinCodes slice.
func (in *ExternalAgentSpec) DeepCopyInto(out *ExternalAgentSpec) {
	*out = *in
	if in.DelegatedTeams != nil {
		in, out := &in.DelegatedTeams, &out.DelegatedTeams
		*out = make([]string, len(*in))
		copy(*out, *in)
	}
	if in.JoinCodes != nil {
		in, out := &in.JoinCodes, &out.JoinCodes
		*out = make([]JoinCode, len(*in))
		copy(*out, *in)
	}
}

// DeepCopy returns a copy of ExternalAgentSpec.
func (in *ExternalAgentSpec) DeepCopy() *ExternalAgentSpec {
	if in == nil {
		return nil
	}
	out := new(ExternalAgentSpec)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyInto copies ExternalAgentStatus including RoomIDs.
func (in *ExternalAgentStatus) DeepCopyInto(out *ExternalAgentStatus) {
	*out = *in
	if in.RoomIDs != nil {
		in, out := &in.RoomIDs, &out.RoomIDs
		*out = make([]string, len(*in))
		copy(*out, *in)
	}
}

// DeepCopy returns a copy of ExternalAgentStatus.
func (in *ExternalAgentStatus) DeepCopy() *ExternalAgentStatus {
	if in == nil {
		return nil
	}
	out := new(ExternalAgentStatus)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyInto copies ExternalAgent.
func (in *ExternalAgent) DeepCopyInto(out *ExternalAgent) {
	*out = *in
	out.TypeMeta = in.TypeMeta
	in.ObjectMeta.DeepCopyInto(&out.ObjectMeta)
	in.Spec.DeepCopyInto(&out.Spec)
	in.Status.DeepCopyInto(&out.Status)
}

// DeepCopy returns a copy of ExternalAgent.
func (in *ExternalAgent) DeepCopy() *ExternalAgent {
	if in == nil {
		return nil
	}
	out := new(ExternalAgent)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyObject implements runtime.Object.
func (in *ExternalAgent) DeepCopyObject() runtime.Object {
	if c := in.DeepCopy(); c != nil {
		return c
	}
	return nil
}

// DeepCopyInto copies ExternalAgentList.
func (in *ExternalAgentList) DeepCopyInto(out *ExternalAgentList) {
	*out = *in
	out.TypeMeta = in.TypeMeta
	in.ListMeta.DeepCopyInto(&out.ListMeta)
	if in.Items != nil {
		in, out := &in.Items, &out.Items
		*out = make([]ExternalAgent, len(*in))
		for i := range *in {
			(*in)[i].DeepCopyInto(&(*out)[i])
		}
	}
}

// DeepCopy returns a copy of ExternalAgentList.
func (in *ExternalAgentList) DeepCopy() *ExternalAgentList {
	if in == nil {
		return nil
	}
	out := new(ExternalAgentList)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyObject implements runtime.Object.
func (in *ExternalAgentList) DeepCopyObject() runtime.Object {
	if c := in.DeepCopy(); c != nil {
		return c
	}
	return nil
}
