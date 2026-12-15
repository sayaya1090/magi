package git

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
)

// Keep the current receipt directly readable. Older receipts stay in the
// same atomic file so a retry after a lost reply can still return its exact
// result. Only writers need to inflate them. V1 writers must reject V2.
const hotReceiptLimit = 64
const maxReceiptBatchBytes = 1 << 20

func (r *managedRecord) supported() bool {
	return (r.Version == 1 && len(r.History) == 0) || (r.Version == 2 && len(r.History) > 0)
}

func (r *managedRecord) operation(id string) (managedOperation, bool, error) {
	if op, ok := r.Operations[id]; ok {
		return op, true, nil
	}
	for i := len(r.History) - 1; i >= 0; i-- {
		z, err := gzip.NewReader(bytes.NewReader(r.History[i]))
		if err != nil {
			return managedOperation{}, false, err
		}
		raw, err := io.ReadAll(io.LimitReader(z, maxReceiptBatchBytes+1))
		z.Close()
		var batch map[string]managedOperation
		if err != nil || len(raw) > maxReceiptBatchBytes || json.Unmarshal(raw, &batch) != nil || len(batch) == 0 {
			return managedOperation{}, false, fmt.Errorf("invalid managed operation history")
		}
		if op, ok := batch[id]; ok {
			return op, true, nil
		}
	}
	return managedOperation{}, false, nil
}

func (r *managedRecord) compactOperations() error {
	if len(r.Operations) <= hotReceiptLimit {
		return nil
	}
	batch := make(map[string]managedOperation)
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		var buf bytes.Buffer
		z := gzip.NewWriter(&buf)
		raw, err := json.Marshal(batch)
		if err != nil || len(raw) > maxReceiptBatchBytes {
			return fmt.Errorf("invalid managed operation batch")
		}
		if _, err = z.Write(raw); err != nil {
			return err
		}
		if err = z.Close(); err != nil {
			return err
		}
		r.History = append(r.History, buf.Bytes())
		r.Version = 2
		clear(batch)
		return nil
	}
	for id, op := range r.Operations {
		if id == r.Change.OperationID {
			continue
		}
		batch[id] = op
		delete(r.Operations, id)
		if len(batch) == hotReceiptLimit {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	return flush()
}
