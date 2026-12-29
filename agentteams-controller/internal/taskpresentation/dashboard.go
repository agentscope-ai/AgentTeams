// Package taskpresentation keeps Dashboard conventions outside task execution.
package taskpresentation

import (
	"net/url"
	"slices"
	"strings"
)

// LegacyPlan is only for clients that still send an explicit selection.
// New plans omit the field so the client can discover views from task data.
type LegacyPlan struct {
	Workbenches []string `json:"workbenches"`
}

func (p LegacyPlan) Valid() bool {
	for _, name := range p.Workbenches {
		switch name {
		case "ppt", "video", "music", "development":
		default:
			return false
		}
	}
	return true
}

func (p LegacyPlan) Apply(record map[string]any) {
	if p.Workbenches != nil {
		slices.Sort(p.Workbenches)
		record["workbenches"] = slices.Compact(p.Workbenches)
	}
}

// CreationNotice is rendered only for a verified creation receipt.
func CreationNotice(id, title, room string) string {
	if id == "" || room == "" {
		return ""
	}
	if title == "" {
		title = id
	}
	escape := func(s string) string { return strings.ReplaceAll(url.QueryEscape(s), "+", "%20") }
	link := "#workbench/tasks/" + escape(id) + "/collaboration?room=" + escape(room)
	return "已受理「" + title + "」，接下来在任务房间规划和执行。[查看任务](" + link + ")"
}
