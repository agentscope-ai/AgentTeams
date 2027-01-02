package grants

// Worker identifies one incarnation of a Worker within a deployment.
func Worker(uid string) Ref {
	return Ref{Kind: "worker", ID: uid}
}

// CredentialSend authorizes delivery to a host, never disclosure to a process.
func CredentialSend(subject Ref, field, host string) Relation {
	return Relation{
		Subject:  subject,
		Action:   "credential.send",
		Resource: Ref{Kind: "agent-env", ID: field},
		Target:   Ref{Kind: "https-host", ID: host},
	}
}

// MCPInvoke models the existing whole-server Consumer binding. Tool-level
// approval and the server's own authentication remain separate checks.
func MCPInvoke(subject Ref, server, consumer string) Relation {
	return Relation{
		Subject:  subject,
		Action:   "mcp.invoke",
		Resource: Ref{Kind: "mcp-server", ID: server},
		Target:   Ref{Kind: "higress-consumer", ID: consumer},
	}
}
