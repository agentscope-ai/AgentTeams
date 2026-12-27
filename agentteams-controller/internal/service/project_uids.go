package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"github.com/agentscope-ai/AgentTeams/agentteams-controller/internal/oss"
)

// ProjectStorageReader is the read-only storage surface the project-uid
// enumerator needs (a subset of oss.StorageClient). It is optional: when
// unset, worker policies carry no ProjectUIDs and project writes stay
// controller-mediated (T-55 fail-closed).
type ProjectStorageReader interface {
	ListObjects(ctx context.Context, prefix string) ([]string, error)
	GetObject(ctx context.Context, key string) ([]byte, error)
}

// projectUIDMeta is the subset of a stored project meta.json the
// enumerator reads. project_uid is the canonical uid (written by
// CreateProject since T-55); project_id is the legacy fallback for metas
// written before the uid field existed.
type projectUIDMeta struct {
	ProjectUID string `json:"project_uid"`
	ProjectID  string `json:"project_id"`
	TeamID     string `json:"team_id"`
	Tasks      []struct {
		AssignedTo string `json:"assigned_to"`
	} `json:"tasks"`
}

// projectUIDsForWorker enumerates the project uids a worker may write
// under projects/<uid>/ (T-55). This is the enumeration source for
// PolicyRequest.ProjectUIDs: the previous code left the field unset, so
// the enumerated-only grant in buildWorkerPolicy was never exercised.
//
// Membership is decided from sources the controller already owns, never
// from a guessed uid: a project qualifies when its meta names the worker's
// team (Team CR WorkerMembers, CR or effective storage name) or when a
// task in the project is assigned to the worker. New projects are found
// under projects/ and legacy ones under the team/global shared/projects/
// prefixes; both are scanned so a worker keeps access to projects that
// predate the migration. A scan or read fault aborts the refresh
// (fail-closed) instead of silently revoking or widening the grant.
func (p *Provisioner) projectUIDsForWorker(ctx context.Context, workerName, teamName string) ([]string, error) {
	if p.projectReader == nil {
		return nil, nil
	}
	memberTeams := map[string]bool{}
	if teamName != "" {
		memberTeams[teamName] = true
	}
	if p.workerReader != nil {
		var teams v1beta1.TeamList
		if err := p.workerReader.List(ctx, &teams); err == nil {
			for _, t := range teams.Items {
				for _, m := range t.Spec.WorkerMembers {
					if m.Name == workerName {
						memberTeams[t.Name] = true
						memberTeams[t.Spec.EffectiveTeamName(t.Name)] = true
					}
				}
			}
		}
	}
	prefixes := []string{"projects/", "shared/projects/"}
	for name := range memberTeams {
		prefixes = append(prefixes, "teams/"+name+"/shared/projects/")
	}
	seen := map[string]bool{}
	var uids []string
	add := func(uid string) {
		if !oss.ValidProjectUID(uid) || seen[uid] {
			return
		}
		seen[uid] = true
		uids = append(uids, uid)
	}
	for _, prefix := range prefixes {
		children, err := p.projectReader.ListObjects(ctx, prefix)
		if err != nil {
			return nil, fmt.Errorf("list %s: %w", prefix, err)
		}
		for _, child := range children {
			if !strings.HasSuffix(child, "/") {
				continue
			}
			data, err := p.projectReader.GetObject(ctx, prefix+child+"meta.json")
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				return nil, fmt.Errorf("read %s%smeta.json: %w", prefix, child, err)
			}
			var meta projectUIDMeta
			if json.Unmarshal(data, &meta) != nil {
				continue
			}
			uid := meta.ProjectUID
			if uid == "" {
				uid = meta.ProjectID
			}
			if uid == "" {
				continue
			}
			if memberTeams[meta.TeamID] {
				add(uid)
				continue
			}
			for _, task := range meta.Tasks {
				if task.AssignedTo == workerName {
					add(uid)
					break
				}
			}
		}
	}
	slices.Sort(uids)
	return uids, nil
}
