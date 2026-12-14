// Package opsqual centralizes the schema qualifier for SQL that addresses
// the ops schema. Migrations create the ops tables in whatever schema the
// configured OPS_DSN names; write SQL must qualify those tables with the
// same schema instead of a hardcoded "ops" literal, or rows land in the
// wrong schema (or every write fails when no schema is literally named
// "ops"). It is configured once at boot from the parsed OPS DSN.
package opsqual

import "sync"

var (
	mu     sync.RWMutex
	schema = "ops"
)

// Set configures the qualifier from the schema parsed out of the OPS DSN.
// It must be called once at boot, before any ops-schema SQL runs. An empty
// name is ignored (the current qualifier is kept).
func Set(name string) {
	if name == "" {
		return
	}
	mu.Lock()
	defer mu.Unlock()
	schema = name
}

// Schema returns the configured ops schema name.
func Schema() string {
	mu.RLock()
	defer mu.RUnlock()
	return schema
}

// Table returns the schema-qualified table name, e.g. Table("outbox")
// yields "ops.outbox" under the default qualifier.
func Table(name string) string {
	mu.RLock()
	defer mu.RUnlock()
	return schema + "." + name
}
