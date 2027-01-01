package server

import "testing"

func TestDictationDraft(t *testing.T) {
	for _, tc := range []struct{ source, edits, want string }{
		{"请价格师提交皮啊，检查MCB权限", "[{\"from\":\"价格师\",\"to\":\"架构师\"},{\"from\":\"皮啊\",\"to\":\"PR\"},{\"from\":\"MCB\",\"to\":\"MCP\"}]", "请架构师提交PR，检查MCP权限"},
		{"不要改3号的“皮啊”", `[{"from":"不","to":"要"},{"from":"3","to":"4"},{"from":"皮啊","to":"PR"}]`, ""},
		{"MCB_test", `[{"from":"MCB","to":"MCP"}]`, ""},
		{"请调整时常", `[{"from":"时常","to":"时长"}]`, "请调整时长"},
		{"只写草稿", `[{"from":"草稿","to":"立即发送"}]`, ""},
	} {
		got := dictationDraft(tc.source, `{"edits":`+tc.edits+`}`)
		if got.Action != "draft" || got.CorrectedText != tc.want {
			t.Fatal(tc, got)
		}
	}
}
