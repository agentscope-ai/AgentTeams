package notify

import (
	"context"
	"reflect"
	"testing"
)

func TestPublisherPausedSkipsPublish(t *testing.T) {
	called := false
	p := &Publisher{Paused: func(context.Context) bool { called = true; return true }}
	stats, err := p.PublishOnce(context.Background())
	if err != nil {
		t.Fatalf("paused publish err = %v", err)
	}
	if !called {
		t.Fatal("paused probe was not consulted")
	}
	if !reflect.DeepEqual(stats, Stats{}) {
		t.Fatalf("paused publish did work: %#v", stats)
	}
}
