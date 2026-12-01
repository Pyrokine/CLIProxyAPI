package cache

import (
	"crypto/sha256"
	"time"
)

type devinResponsesReplayKey struct {
	scope   [sha256.Size]byte
	content [sha256.Size]byte
}

type devinResponsesReceipt struct {
	kind      string
	modelUID  string
	expiresAt time.Time
}

// Keep issuance digests only; the client returns the opaque carrier itself.
var devinResponsesReceipts = NewBoundedLRU[devinResponsesReplayKey, devinResponsesReceipt](4096, nil)

func RememberDevinResponsesReasoning(scope [sha256.Size]byte, raw, kind, modelUID string) {
	key := devinResponsesReplayKey{scope: scope, content: sha256.Sum256([]byte(raw))}
	devinResponsesReceipts.GetOrAdd(
		key, func() devinResponsesReceipt {
			return devinResponsesReceipt{kind: kind, modelUID: modelUID, expiresAt: time.Now().Add(signatureCacheTTL)}
		},
	)
}

func DevinResponsesReasoningReceipt(scope [sha256.Size]byte, raw string) (kind, modelUID string) {
	key := devinResponsesReplayKey{scope: scope, content: sha256.Sum256([]byte(raw))}
	if receipt, ok := devinResponsesReceipts.get(key); ok && time.Now().Before(receipt.expiresAt) {
		return receipt.kind, receipt.modelUID
	}
	return "", ""
}
