package auth

import (
	"crypto/sha256"
	"encoding/hex"
)

const InviteTokenHashPrefix = "sha256:"

func HashInviteToken(token string) string {
	hash := sha256.Sum256([]byte(token))
	return InviteTokenHashPrefix + hex.EncodeToString(hash[:])
}
