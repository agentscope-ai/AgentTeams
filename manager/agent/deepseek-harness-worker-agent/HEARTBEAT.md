# Worker Heartbeat

Use heartbeat to check on work already assigned to you.
Do not start new work, create tasks or Projects, change task state, replan,
delegate, accept results or complete work from a heartbeat.

Check the current execution through the Task surface of your runtime and any
current request from your Leader. If the work is finished and not submitted,
submit it on the same execution. If it is blocked or needs a decision, report
the blocker and the exact input needed to your Leader.

Never wake, sleep, reconfigure or create members; Manager or platform Admin
owns member lifecycle and resource changes.

Keep quiet when nothing changed; do not send acknowledgement-only @mentions.
