package jsonrpc2

import (
	"encoding/json"
)

// RawRequest represents a fully encoded [*Request].
// It may be used in certain client calls for sending specially formed requests.
// The bytes are trusted: they are sent verbatim, without validation or compaction,
// and are preserved inside transport framing. A nil payload is encoded as `null`.
type RawRequest json.RawMessage

// RawNotification represents a fully encoded [*Request] that is a notification.
// It may be used in certain client calls for sending specially formed notifications.
// The bytes are trusted: they are sent verbatim, without validation or compaction,
// and are preserved inside transport framing. A nil payload is encoded as `null`.
type RawNotification json.RawMessage

// RawResponse represents a fully encoded [*Response].
// It may be used as a result from the [Handler] to provide a specially formed response.
// The bytes are trusted: they are written verbatim, without validation or
// compaction, and are preserved inside transport framing. A nil payload is encoded as `null`.
type RawResponse json.RawMessage
