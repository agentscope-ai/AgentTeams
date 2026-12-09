package notify

// IsKnownEventKind reports whether kind is in the event -> signal catalog
// (the only kinds the publisher can route).
func IsKnownEventKind(kind string) bool {
	_, ok := eventKinds[kind]
	return ok
}

// KnownEventKinds lists the catalog kinds (sorted for stable output).
func KnownEventKinds() []string {
	out := make([]string, 0, len(eventKinds))
	for kind := range eventKinds {
		out = append(out, kind)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}
