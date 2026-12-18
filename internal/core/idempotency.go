package core

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"dorothy/internal/model"
	"dorothy/internal/storage"
)

type inFlightRequest struct {
	done chan struct{}
}

// canonicalRequestHash returns a deterministic SHA-256 digest over action, target,
// workspace, expected version, and canonicalized JSON parameters so identical retries
// match regardless of JSON whitespace or key order while mutated parameters are rejected (V2-47).
func canonicalRequestHash(action, targetID, workspace string, expectedVersion *int64, rawParams json.RawMessage) string {
	var canonicalParams string
	trimmed := strings.TrimSpace(string(rawParams))
	if trimmed != "" && trimmed != "null" {
		var parsed any
		if err := json.Unmarshal(rawParams, &parsed); err == nil {
			if norm, mErr := json.Marshal(parsed); mErr == nil {
				canonicalParams = string(norm)
			} else {
				canonicalParams = trimmed
			}
		} else {
			canonicalParams = trimmed
		}
	}
	h := sha256.New()
	h.Write([]byte(strings.TrimSpace(action)))
	h.Write([]byte{0})
	h.Write([]byte(strings.TrimSpace(targetID)))
	h.Write([]byte{0})
	h.Write([]byte(strings.TrimSpace(workspace)))
	h.Write([]byte{0})
	if expectedVersion != nil {
		h.Write([]byte(fmt.Sprintf("%d", *expectedVersion)))
	}
	h.Write([]byte{0})
	h.Write([]byte(canonicalParams))
	return hex.EncodeToString(h.Sum(nil))
}

// acquireIdempotencySlot serializes concurrent retries carrying the same
// (client_id, request_id) so at most one execution runs while peers wait for its
// persisted ledger outcome (V2-47).
func (e *Engine) acquireIdempotencySlot(key string) func() {
	for {
		e.idempMu.Lock()
		if existing, busy := e.inFlight[key]; busy {
			e.idempMu.Unlock()
			<-existing.done
			continue
		}
		slot := &inFlightRequest{done: make(chan struct{})}
		e.inFlight[key] = slot
		e.idempMu.Unlock()

		return func() {
			e.idempMu.Lock()
			delete(e.inFlight, key)
			close(slot.done)
			e.idempMu.Unlock()
		}
	}
}

// executeIdempotent wraps a mutating operation in durable (client_id, request_id)
// deduplication. If clientID or requestID is empty, fn runs directly without ledger tracking.
func (e *Engine) executeIdempotent(
	clientID string,
	requestID string,
	action string,
	targetID string,
	workspace string,
	expectedVersion *int64,
	rawParams json.RawMessage,
	fn func() (any, int, *ActionExecError),
) (data any, status int, replayed bool, execErr *ActionExecError) {
	cid := strings.TrimSpace(clientID)
	rid := strings.TrimSpace(requestID)
	if cid == "" || rid == "" || e.store == nil {
		d, s, err := fn()
		return d, s, false, err
	}

	key := storage.RequestLedgerKey(cid, rid)
	release := e.acquireIdempotencySlot(key)
	defer release()

	paramsHash := canonicalRequestHash(action, targetID, workspace, expectedVersion, rawParams)

	if rec, found, err := e.store.GetRequestLedger(cid, rid); err != nil {
		return nil, http.StatusInternalServerError, false, &ActionExecError{
			Status:  http.StatusInternalServerError,
			Code:    "storage_error",
			Message: err.Error(),
		}
	} else if found {
		if rec.ParamsHash != paramsHash {
			return nil, http.StatusConflict, false, &ActionExecError{
				Status:  http.StatusConflict,
				Code:    "request_id_conflict",
				Message: fmt.Sprintf("request_id %q for client %q was already used with different parameters", rid, cid),
			}
		}
		var decoded any
		if len(rec.ResponseJSON) > 0 {
			if uErr := json.Unmarshal(rec.ResponseJSON, &decoded); uErr != nil {
				return nil, http.StatusInternalServerError, false, &ActionExecError{
					Status:  http.StatusInternalServerError,
					Code:    "storage_error",
					Message: fmt.Sprintf("decode cached idempotent response: %v", uErr),
				}
			}
		}
		st := rec.StatusCode
		if st == 0 {
			st = http.StatusOK
		}
		return decoded, st, true, nil
	}

	result, statusCode, callErr := fn()
	if callErr != nil {
		return nil, callErr.Status, false, callErr
	}
	if statusCode == 0 {
		statusCode = http.StatusOK
	}

	encoded, err := json.Marshal(result)
	if err != nil {
		return nil, http.StatusInternalServerError, false, &ActionExecError{
			Status:  http.StatusInternalServerError,
			Code:    "marshal_error",
			Message: fmt.Sprintf("encode idempotent response: %v", err),
		}
	}

	if _, saveErr := e.store.SaveRequestLedger(model.RequestLedgerRecord{
		ClientID:     cid,
		RequestID:    rid,
		Action:       action,
		TargetID:     strings.TrimSpace(targetID),
		ParamsHash:   paramsHash,
		StatusCode:   statusCode,
		ResponseJSON: encoded,
		CreatedAt:    e.now().UTC(),
	}); saveErr != nil {
		if errors.Is(saveErr, storage.ErrRequestIDConflict) {
			return nil, http.StatusConflict, false, &ActionExecError{
				Status:  http.StatusConflict,
				Code:    "request_id_conflict",
				Message: fmt.Sprintf("request_id %q for client %q was already used with different parameters", rid, cid),
			}
		}
		return nil, http.StatusInternalServerError, false, &ActionExecError{
			Status:  http.StatusInternalServerError,
			Code:    "storage_error",
			Message: saveErr.Error(),
		}
	}

	return result, statusCode, false, nil
}
