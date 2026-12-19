// Command sign-claims prints an X-Atf-* claims signature for a caller.
// usage: go run ./scripts/sign-claims -secret S -actor w1 -team team-a -request-id r1
package main

import (
	"flag"
	"fmt"
	"time"

	"github.com/agentscope-ai/AgentTeams/agentteams-service/internal/modules/task"
)

func main() {
	secret := flag.String("secret", "", "HMAC secret")
	actorType := flag.String("actor-type", "worker", "actor type")
	actor := flag.String("actor", "", "actor id")
	onBehalf := flag.String("on-behalf-of", "", "on-behalf-of id")
	team := flag.String("team", "", "team id")
	requestID := flag.String("request-id", "", "request id")
	traceID := flag.String("trace-id", "", "trace id")
	jti := flag.String("token-jti", "", "token jti")
	issued := flag.Int64("issued-at", time.Now().Unix(), "issued-at unix seconds")
	v1 := flag.Bool("v1", false, "sign v1 (audience-scoped) claims")
	audience := flag.String("audience", "agentteams-service", "v1 audience")
	project := flag.String("project", "", "project uid")
	flag.Parse()
	if *v1 {
		c := task.ClaimsV1{Audience: *audience, ActorType: *actorType, ActorID: *actor, OnBehalfOf: *onBehalf, TeamID: *team, ProjectUID: *project, RequestID: *requestID, TraceID: *traceID, TokenJTI: *jti, IssuedAt: *issued}
		fmt.Printf("%d %s\n", c.IssuedAt, task.SignV1(*secret, c))
		return
	}
	c := task.Claims{
		ActorType: *actorType, ActorID: *actor, OnBehalfOf: *onBehalf,
		TeamID: *team, RequestID: *requestID, TraceID: *traceID,
		TokenJTI: *jti, IssuedAt: *issued,
	}
	fmt.Printf("%d %s\n", c.IssuedAt, task.Sign(*secret, c))
}
