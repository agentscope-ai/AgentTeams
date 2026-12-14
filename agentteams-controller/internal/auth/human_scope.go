package auth

import (
	"context"
	"fmt"
	"sort"

	v1beta1 "github.com/agentscope-ai/AgentTeams/agentteams-controller/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// HumanAccessibleTeams resolves the team set a Human CR controls. It mirrors
// the Matrix authenticator's L2 scope: explicit accessibleTeams plus teams
// where the human is the admin or an explicit human member. L1 (admin)
// resolves to every Team in the namespace; L3 cannot own an assistant.
func HumanAccessibleTeams(ctx context.Context, c client.Client, namespace string, human *v1beta1.Human) ([]string, error) {
	if human == nil {
		return nil, fmt.Errorf("human is required")
	}
	if !human.DeletionTimestamp.IsZero() {
		return nil, fmt.Errorf("human %q is being deleted", human.Name)
	}
	var teamList v1beta1.TeamList
	if err := c.List(ctx, &teamList, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("list teams for human %q: %w", human.Name, err)
	}
	seen := make(map[string]struct{})
	out := make([]string, 0)
	add := func(name string) {
		if name == "" {
			return
		}
		if _, ok := seen[name]; ok {
			return
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	switch human.Spec.PermissionLevel {
	case 1:
		for i := range teamList.Items {
			add(teamList.Items[i].Name)
		}
	case 2:
		for _, name := range human.Spec.AccessibleTeams {
			add(name)
		}
		for i := range teamList.Items {
			team := &teamList.Items[i]
			member := team.Spec.Admin != nil && team.Spec.Admin.Name == human.Name
			for _, hm := range team.Spec.HumanMembers {
				if hm.MatrixUserID != "" && human.Status.MatrixUserID != "" {
					member = member || hm.MatrixUserID == human.Status.MatrixUserID
				} else if hm.Name != "" {
					member = member || hm.Name == human.Name
				}
			}
			if member {
				add(team.Name)
			}
		}
	default:
		return nil, fmt.Errorf("human %q has unsupported permissionLevel %d for delegation (1=admin, 2=team)", human.Name, human.Spec.PermissionLevel)
	}
	sort.Strings(out)
	return out, nil
}
