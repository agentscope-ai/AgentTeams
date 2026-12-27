package service

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path"
)

// TeamAssistantRecipient keeps room identity independent of the current Leader
// and distinguishes a recreated Human even when its Matrix name is reused.
func TeamAssistantRecipient(user, humanUID string) string {
	sum := sha256.Sum256([]byte(user + "\x00" + humanUID))
	return hex.EncodeToString(sum[:16])
}

// Topics are indexed by the verified primary DM incarnation. Only the
// controller assigns room IDs. Keep role context and task records separate.
type AssistantTopic struct {
	ID            string `json:"id"`
	RoomID        string `json:"roomId"`
	Title         string `json:"title"`
	CreatedAt     int64  `json:"createdAt"`
	SessionPurged bool   `json:"sessionPurged,omitempty"`
	Deleting      bool   `json:"deleting,omitempty"`
	Deleted       bool   `json:"deleted,omitempty"`
	RestoredAt    int64  `json:"restoredAt,omitempty"`
	ArchivedAt    int64  `json:"archivedAt,omitempty"`
}

func AssistantTopicKey(prefix, room, agent, uid string) string {
	return path.Join(prefix, "topics", fmt.Sprintf("%x.json", sha256.Sum256([]byte(room+"|"+agent+"|"+uid))))
}
