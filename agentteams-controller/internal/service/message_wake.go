package service

import (
	"context"
	"fmt"
	"strings"
	"time"

	v1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/matrix"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/resourcereader"
	"golang.org/x/sync/singleflight"
	"k8s.io/utils/lru"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const roleTeamWorker = "worker"
const roleTeamLeader = "team_leader"

// These are informer indexes, not selectors sent to the Kubernetes API.
// The Sleeping index loses its entry on wake and regains it on the next sleep.
const WakeIndex = "agentteams.matrixWake"

func WakeKeys(obj client.Object) []string {
	if !obj.GetDeletionTimestamp().IsZero() {
		return nil
	}
	switch x := obj.(type) {
	case *v1.Worker:
		// Keep the room binding for awake Workers so private messages never
		// fall through to a remote room lookup. Only sleepers match an @.
		if sleepingWorker(x) && x.Status.MatrixUserID != "" {
			return []string{x.Status.MatrixUserID, x.Status.RoomID}
		}
		return []string{x.Status.RoomID}
	case *v1.Human:
		return []string{x.Status.MatrixUserID}
	case *v1.Team:
		keys := []string{x.Status.TeamRoomID, x.Status.LeaderDMRoomID, "team:" + x.Name, "team:" + x.Spec.EffectiveTeamName(x.Name)}
		for _, m := range x.Status.Members {
			keys = append(keys, m.MatrixUserID, m.RoomID)
		}
		return keys
	}
	return nil
}

func IndexWakeRoutes(ctx context.Context, index client.FieldIndexer) error {
	for _, obj := range []client.Object{&v1.Worker{}, &v1.Human{}, &v1.Team{}} {
		if err := index.IndexField(ctx, obj, WakeIndex, WakeKeys); err != nil {
			return err
		}
	}
	return nil
}

type RoomLookup interface {
	LookupRoom(context.Context, string) (matrix.RoomMetadata, error)
}

type ObjectReader interface {
	GetObject(context.Context, string) ([]byte, error)
}

type MessageWakeRouter struct {
	client    client.Client
	namespace string
	matrix    RoomLookup
	store     ObjectReader
	reader    *resourcereader.Reader
	rooms     *lru.Cache
	woken     *lru.Cache
	flight    singleflight.Group
}

func NewMessageWakeRouter(c client.Client, namespace string, rooms RoomLookup, store ObjectReader) *MessageWakeRouter {
	return &MessageWakeRouter{client: c, namespace: namespace, matrix: rooms, store: store,
		rooms: lru.New(4096), woken: lru.New(1024)}
}

// WithResourceReader wires the R3-2 P5 service internal read face.
// When configured, lookup() lists CR-shaped documents from the
// service and filters them in memory with WakeKeys (the same index
// predicate the informer field index used); otherwise it keeps the
// CR field-indexed List.
func (r *MessageWakeRouter) WithResourceReader(reader *resourcereader.Reader) *MessageWakeRouter {
	r.reader = reader
	return r
}

func (r *MessageWakeRouter) lookup(ctx context.Context, key string, list client.ObjectList) error {
	if r.reader != nil && r.reader.Configured() {
		return r.lookupService(ctx, key, list)
	}
	return r.client.List(ctx, list, client.InNamespace(r.namespace), client.MatchingFields{WakeIndex: key})
}

func (r *MessageWakeRouter) lookupService(ctx context.Context, key string, list client.ObjectList) error {
	switch l := list.(type) {
	case *v1.WorkerList:
		var all v1.WorkerList
		if err := r.reader.ListWorkers(ctx, &all); err != nil {
			return err
		}
		l.Items = nil
		for _, item := range all.Items {
			if containsWakeKey(WakeKeys(&item), key) {
				l.Items = append(l.Items, item)
			}
		}
		return nil
	case *v1.HumanList:
		var all v1.HumanList
		if err := r.reader.ListHumans(ctx, &all); err != nil {
			return err
		}
		l.Items = nil
		for _, item := range all.Items {
			if containsWakeKey(WakeKeys(&item), key) {
				l.Items = append(l.Items, item)
			}
		}
		return nil
	case *v1.TeamList:
		var all v1.TeamList
		if err := r.reader.ListTeams(ctx, &all); err != nil {
			return err
		}
		l.Items = nil
		for _, item := range all.Items {
			if containsWakeKey(WakeKeys(&item), key) {
				l.Items = append(l.Items, item)
			}
		}
		return nil
	}
	return fmt.Errorf("message wake: unsupported list type %T", list)
}

func containsWakeKey(keys []string, key string) bool {
	for _, k := range keys {
		if k == key {
			return true
		}
	}
	return false
}

// Route resolves the current recipient before attempting an optimistic write.
func (r *MessageWakeRouter) Route(ctx context.Context, room, sender, target string, now time.Time) error {
	if !strings.HasPrefix(room, "!") || len(room) > 255 || !strings.HasPrefix(sender, "@") ||
		(target != "" && !strings.HasPrefix(target, "@")) {
		return nil
	}
	_, err, _ := r.flight.Do(fmt.Sprintf("route:%q:%q:%q", room, sender, target), func() (any, error) {
		w, err := r.resolve(ctx, room, sender, target, now)
		if err != nil || !r.pending(w) {
			return nil, err
		}
		return nil, r.wake(ctx, w, now)
	})
	return err
}

func (r *MessageWakeRouter) resolve(ctx context.Context, room, sender, target string, now time.Time) (*v1.Worker, error) {
	if target != "" {
		return r.mentionedWorker(ctx, room, target)
	}
	var humans v1.HumanList
	if err := r.lookup(ctx, sender, &humans); err != nil || len(humans.Items) != 1 {
		return nil, err
	}
	human := &humans.Items[0]
	var workers v1.WorkerList
	if err := r.lookup(ctx, room, &workers); err != nil || len(workers.Items) > 1 {
		return nil, err
	}
	if len(workers.Items) == 1 {
		return &workers.Items[0], nil
	}
	var teams v1.TeamList
	if err := r.lookup(ctx, room, &teams); err != nil || len(teams.Items) > 1 {
		return nil, err
	}
	if len(teams.Items) == 1 {
		t := &teams.Items[0]
		if room == t.Status.TeamRoomID || (room == t.Status.LeaderDMRoomID && TeamAdminHuman(t, human)) {
			return r.leader(ctx, t)
		}
		return nil, nil
	}
	return r.dynamicRoomLeader(ctx, room, human, now)
}

func (r *MessageWakeRouter) mentionedWorker(ctx context.Context, room, target string) (*v1.Worker, error) {
	var workers v1.WorkerList
	if err := r.lookup(ctx, target, &workers); err != nil || len(workers.Items) != 1 {
		return nil, err
	}
	w := &workers.Items[0]
	if !r.pending(w) {
		return nil, nil
	}
	if room == w.Status.RoomID {
		return w, nil
	}
	var teams v1.TeamList
	if err := r.lookup(ctx, room, &teams); err != nil || len(teams.Items) != 1 {
		return nil, err
	}
	t := &teams.Items[0]
	if !isTeamMemberRef(t, w.Name) {
		return nil, nil
	}
	for _, m := range t.Status.Members {
		if m.Name == w.Name && m.MatrixUserID == target && (m.Role == roleTeamWorker || m.Role == roleTeamLeader) &&
			(room == m.RoomID || room == t.Status.TeamRoomID || (room == t.Status.LeaderDMRoomID && m.Role == roleTeamLeader)) {
			return w, nil
		}
	}
	return nil, nil
}

// isTeamMemberRef reports whether name is a referenced member of the team
// with a wakeable role: "team_leader", "worker", or a legacy empty role.
func isTeamMemberRef(team *v1.Team, name string) bool {
	for _, ref := range team.Spec.WorkerMembers {
		if ref.Name == name {
			return ref.Role == "" || ref.Role == roleTeamWorker || ref.Role == roleTeamLeader
		}
	}
	return false
}

func (r *MessageWakeRouter) leader(ctx context.Context, team *v1.Team) (*v1.Worker, error) {
	name := ""
	for _, member := range team.Spec.WorkerMembers {
		if member.Role == roleTeamLeader {
			if name != "" {
				return nil, nil
			}
			name = member.Name
		}
	}
	if name == "" {
		return nil, nil
	}
	var w v1.Worker
	if r.reader != nil && r.reader.Configured() {
		found, err := r.reader.GetWorker(ctx, name, &w)
		if err != nil || !found {
			return nil, nil
		}
		return &w, nil
	}
	if err := r.client.Get(ctx, client.ObjectKey{Namespace: r.namespace, Name: name}, &w); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	return &w, nil
}

// Ignore stale informer snapshots only for the exact incarnation and version
// successfully woken. A later sleep must be actionable immediately.
func (r *MessageWakeRouter) pending(w *v1.Worker) bool {
	if !sleepingWorker(w) || w.Status.MatrixUserID == "" {
		return false
	}
	version, ok := r.woken.Get(w.UID)
	return w.UID == "" || w.ResourceVersion == "" || !ok || version != w.ResourceVersion
}

func (r *MessageWakeRouter) wake(ctx context.Context, w *v1.Worker, now time.Time) error {
	_, err, _ := r.flight.Do("worker:"+w.Name+":"+w.ResourceVersion, func() (any, error) {
		if !r.pending(w) {
			return nil, nil
		}
		if err := wakeWorker(ctx, r.client, w, messageWake, now); err != nil {
			return nil, err
		}
		r.woken.Add(w.UID, w.ResourceVersion)
		return nil, nil
	})
	return err
}
