package turns

// Request identities (core/requests.js, turns.md §10, SEM-REQ-001 to 005): a request
// a Bot names itself (message_bot's request_id) is sent once, however often it
// repeats it. The name belongs to the caller and the conversation it asked from;
// what it asked is remembered by a fingerprint; the receipt is written before the
// message goes out, so a restart cannot turn a lost answer into a second delivery,
// and an admission whose outcome is not known is never sent again.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// RequestNameMax is the longest request name.
const RequestNameMax = 200

// RequestRecord is state.requests[key].
type RequestRecord struct {
	Fingerprint     string `json:"fingerprint"`
	Outcome         string `json:"outcome"` // pending, delivered, uncertain
	At              int64  `json:"at"`
	Receipt         string `json:"receipt,omitempty"`
	DeliveryID      string `json:"deliveryId,omitempty"`
	DeliveryReceipt string `json:"deliveryReceipt,omitempty"`
}

// RequestIdentity names one request: the caller's key and a fingerprint of what
// it asked. Unsent marks an admission that decided before anything went out.
type RequestIdentity struct {
	Key    string
	Print  string
	Unsent bool
}

// RequestOutcome is what a named request means for its caller.
type RequestOutcome struct {
	Status  string // replay, conflict, uncertain, expired, readonly, sent
	Receipt string
}

// requestPayload is what a message_bot request asked, in the order the JS host
// fingerprinted it.
type requestPayload struct {
	To              string `json:"to"`
	Message         string `json:"message"`
	ReplyTo         string `json:"reply_to"`
	When            string `json:"when"`
	WorkIntent      string `json:"work_intent,omitempty"`
	WorkItemID      string `json:"work_item_id,omitempty"`
	Acceptance      string `json:"acceptance,omitempty"`
	NewConversation bool   `json:"new_conversation,omitempty"`
	Conversation    string `json:"conversation,omitempty"`
}

// fingerprint is JSON.stringify's bytes, hashed.
func fingerprint(payload any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(payload)
	sum := sha256.Sum256(bytes.TrimRight(buf.Bytes(), "\n"))
	return hex.EncodeToString(sum[:])
}

func requestIdentity(caller, context, name string, payload any) *RequestIdentity {
	return &RequestIdentity{Key: caller + "\x00" + context + "\x00" + name, Print: fingerprint(payload)}
}

func (e *Engine) verdict(r *RequestIdentity, record *RequestRecord) *RequestOutcome {
	if record.Fingerprint != r.Print {
		return &RequestOutcome{Status: "conflict"}
	}
	if record.DeliveryID != "" && e.inbox.rows[record.DeliveryID] != nil {
		return &RequestOutcome{Status: "replay", Receipt: e.inboxReceipt(record.DeliveryID, record.DeliveryReceipt)}
	}
	switch record.Outcome {
	case "delivered":
		if record.Receipt == "" {
			return &RequestOutcome{Status: "expired"}
		}
		return &RequestOutcome{Status: "replay", Receipt: record.Receipt}
	case "uncertain":
		return &RequestOutcome{Status: "uncertain"}
	}
	return nil
}

// knownRequest is what is known of a request admitted before; nil when it never was.
func (e *Engine) knownRequest(r *RequestIdentity) *RequestOutcome {
	record := e.requests[r.Key]
	if record == nil {
		return nil
	}
	if outcome := e.verdict(r, record); outcome != nil {
		return outcome
	}
	// Admitted and not settled: the call was cut short.
	return &RequestOutcome{Status: "uncertain"}
}

// admitRequest reserves a request's name, saves its receipt, then runs the work.
func (e *Engine) admitRequest(r *RequestIdentity, work func() (string, error)) (RequestOutcome, error) {
	if seen := e.knownRequest(r); seen != nil {
		return *seen, nil
	}
	if e.readOnly() || e.closed {
		return RequestOutcome{Status: "readonly"}, nil
	}
	fresh := &RequestRecord{Fingerprint: r.Print, Outcome: "pending", At: e.now()}
	e.requests[r.Key] = fresh
	e.touch(FieldRequests, r.Key)
	if err := e.save(true); err != nil {
		delete(e.requests, r.Key)
		e.touch(FieldRequests, r.Key)
		e.warn("godbot: the receipt of the request was not saved: %s", err)
		return RequestOutcome{}, err
	}
	receipt, err := work()
	if err != nil {
		// The message may have gone out; it is not sent again.
		fresh.Outcome, fresh.At = "uncertain", e.now()
		e.requests[r.Key] = fresh
		e.touch(FieldRequests, r.Key)
		e.saveSoon()
		return RequestOutcome{}, err
	}
	if r.Unsent {
		// Nothing went out: the name is free again once its removal is saved.
		delete(e.requests, r.Key)
		e.touch(FieldRequests, r.Key)
		if err := e.save(true); err != nil {
			fresh.Outcome, fresh.At = "uncertain", e.now()
			e.requests[r.Key] = fresh
			e.touch(FieldRequests, r.Key)
			e.warn("godbot: the removal of the request receipt was not saved: %s", err)
		}
		return RequestOutcome{Status: "sent", Receipt: receipt}, nil
	}
	fresh.Outcome, fresh.Receipt, fresh.At = "delivered", receipt, e.now()
	e.touch(FieldRequests, r.Key)
	e.saveSoon()
	return RequestOutcome{Status: "sent", Receipt: receipt}, nil
}

// bindInboxRequest ties a request's receipt to the inbox row it admitted; the
// returned func undoes it.
func (e *Engine) bindInboxRequest(r *RequestIdentity, id, receipt string) func() {
	if r == nil {
		return nil
	}
	record := e.requests[r.Key]
	if record == nil {
		return nil
	}
	record.DeliveryID, record.DeliveryReceipt = id, receipt
	e.touch(FieldRequests, r.Key)
	return func() {
		record.DeliveryID, record.DeliveryReceipt = "", ""
		e.touch(FieldRequests, r.Key)
	}
}
