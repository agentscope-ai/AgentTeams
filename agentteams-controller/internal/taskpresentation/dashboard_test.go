package taskpresentation

import "testing"

func TestCreationNotice(t *testing.T) {
	if got := CreationNotice("task/a", "任务", "!room+abc:example.org"); got != "已受理「任务」，接下来在任务房间规划和执行。[查看任务](#workbench/tasks/task%2Fa/collaboration?room=%21room%2Babc%3Aexample.org)" {
		t.Fatal(got)
	}
	if got := CreationNotice("task", "任务", ""); got != "" {
		t.Fatal(got)
	}
}
