package signalcli

// Wire types for signal-cli's JSON output: the params of a "receive"
// notification.

type receiveEvent struct {
	Account   string    `json:"account"`
	Envelope  *envelope `json:"envelope"`
	Exception *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"exception"`
}

type envelope struct {
	SourceNumber string       `json:"sourceNumber"`
	SourceUUID   string       `json:"sourceUuid"`
	SourceName   string       `json:"sourceName"`
	Timestamp    int64        `json:"timestamp"`
	DataMessage  *dataMessage `json:"dataMessage"`
	// ReceiptMessage acknowledges messages we sent (by sent timestamp).
	ReceiptMessage *struct {
		When       int64   `json:"when"`
		IsRead     bool    `json:"isRead"`
		Timestamps []int64 `json:"timestamps"`
	} `json:"receiptMessage"`
	SyncMessage *struct {
		SentMessage *sentMessage `json:"sentMessage"`
	} `json:"syncMessage"`
}

type dataMessage struct {
	Timestamp   int64        `json:"timestamp"`
	Message     string       `json:"message"`
	GroupInfo   *groupInfo   `json:"groupInfo"`
	Mentions    []mention    `json:"mentions"`
	Quote       *quote       `json:"quote"`
	Reaction    *reaction    `json:"reaction"`
	Attachments []attachment `json:"attachments"`
}

// sentMessage is a sync message: destination fields plus an unwrapped data message.
type sentMessage struct {
	DestinationNumber string `json:"destinationNumber"`
	DestinationUUID   string `json:"destinationUuid"`
	dataMessage
}

type groupInfo struct {
	GroupID   string `json:"groupId"`
	GroupName string `json:"groupName"`
}

type mention struct {
	Name   string `json:"name"`
	Number string `json:"number"`
	UUID   string `json:"uuid"`
	Start  int    `json:"start"`
	Length int    `json:"length"`
}

type quote struct {
	ID           int64  `json:"id"`
	AuthorNumber string `json:"authorNumber"`
	AuthorUUID   string `json:"authorUuid"`
	Text         string `json:"text"`
}

type reaction struct {
	Emoji               string `json:"emoji"`
	TargetAuthorNumber  string `json:"targetAuthorNumber"`
	TargetAuthorUUID    string `json:"targetAuthorUuid"`
	TargetSentTimestamp int64  `json:"targetSentTimestamp"`
	IsRemove            bool   `json:"isRemove"`
}

type attachment struct {
	ContentType string  `json:"contentType"`
	Filename    *string `json:"filename"`
	ID          string  `json:"id"`
	Size        *int64  `json:"size"`
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func derefI(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}
