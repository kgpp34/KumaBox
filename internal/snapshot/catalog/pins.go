package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kumabox/kumabox/internal/errdefs"
	"github.com/kumabox/kumabox/internal/metadata"
	"github.com/kumabox/kumabox/internal/types"
)

const pinKeySeparator = "|"

type pinData struct {
	SnapshotID string    `json:"snapshot_id"`
	Holder     string    `json:"holder"`
	Reason     string    `json:"reason,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

func pinKey(id types.SnapshotID, holder string) string {
	return id.String() + pinKeySeparator + holder
}

func decodePin(key string, raw []byte) (types.SnapshotPin, error) {
	var data pinData
	if err := json.Unmarshal(raw, &data); err != nil {
		return types.SnapshotPin{}, corrupt(err)
	}
	id, err := types.ParseSnapshotID(data.SnapshotID)
	if err != nil {
		return types.SnapshotPin{}, corrupt(err)
	}
	pin := types.SnapshotPin{
		SnapshotID: id,
		Holder:     data.Holder,
		Reason:     data.Reason,
		CreatedAt:  data.CreatedAt.UTC(),
	}
	if err := pin.Validate(); err != nil {
		return types.SnapshotPin{}, corrupt(err)
	}
	if pinKey(pin.SnapshotID, pin.Holder) != key {
		return types.SnapshotPin{}, corrupt(errors.New("snapshot pin key differs from payload"))
	}
	return pin, nil
}

// Pin durably binds an external holder to a ready snapshot so removal and LRU
// eviction refuse to reclaim it. Repeated calls with the same (snapshot, holder)
// are idempotent and preserve the original CreatedAt timestamp.
func (s *Store) Pin(ctx context.Context, reference, holder, reason string, now time.Time) (types.SnapshotPin, error) {
	if s == nil || s.store == nil {
		return types.SnapshotPin{}, errors.New("snapshot catalog is not configured")
	}
	if err := (types.SnapshotPinOptions{Holder: holder, Reason: reason}).Validate(); err != nil {
		return types.SnapshotPin{}, errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, err)
	}
	if now.IsZero() {
		return types.SnapshotPin{}, errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, errors.New("snapshot pin creation time must be set"))
	}
	var result types.SnapshotPin
	err := s.store.Update(ctx, func(writer metadata.Writer) error {
		record, err := resolve(ctx, writer, reference)
		if err != nil {
			return err
		}
		if !record.Ready || record.Deleting {
			return notFound(reference)
		}
		id, err := types.ParseSnapshotID(record.ID)
		if err != nil {
			return corrupt(err)
		}
		key := pinKey(id, holder)
		if raw, exists, err := writer.Get(ctx, CollectionPins, key); err != nil {
			return err
		} else if exists {
			existing, err := decodePin(key, raw)
			if err != nil {
				return err
			}
			if reason != "" && existing.Reason != reason {
				existing.Reason = reason
				updated, err := json.Marshal(pinData{
					SnapshotID: existing.SnapshotID.String(),
					Holder:     existing.Holder,
					Reason:     existing.Reason,
					CreatedAt:  existing.CreatedAt.UTC(),
				})
				if err != nil {
					return err
				}
				if err := writer.Put(ctx, CollectionPins, key, updated); err != nil {
					return err
				}
			}
			result = existing
			return nil
		}
		pin := types.SnapshotPin{
			SnapshotID: id,
			Holder:     holder,
			Reason:     reason,
			CreatedAt:  now.UTC(),
		}
		if err := pin.Validate(); err != nil {
			return errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, err)
		}
		raw, err := json.Marshal(pinData{
			SnapshotID: pin.SnapshotID.String(),
			Holder:     pin.Holder,
			Reason:     pin.Reason,
			CreatedAt:  pin.CreatedAt.UTC(),
		})
		if err != nil {
			return err
		}
		if err := writer.Put(ctx, CollectionPins, key, raw); err != nil {
			return err
		}
		result = pin
		return nil
	})
	return result, errdefs.WithContext(err, errdefs.ContextInfo{
		Operation: "pin snapshot",
		Entity:    reference,
		Phase:     "metadata",
		Action:    "check the snapshot name or ID and retry",
	})
}

// Unpin idempotently releases a holder's durable pin on a snapshot. If an
// immutable snapshot ID is supplied for an already-deleted snapshot, any
// matching pin record is still removed without failing.
func (s *Store) Unpin(ctx context.Context, reference, holder string) error {
	if s == nil || s.store == nil {
		return errors.New("snapshot catalog is not configured")
	}
	if err := types.ValidateSnapshotPinHolder(holder); err != nil {
		return errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, err)
	}
	err := s.store.Update(ctx, func(writer metadata.Writer) error {
		record, err := resolve(ctx, writer, reference)
		if err != nil {
			if code, ok := errdefs.CodeOf(err); ok && code == errdefs.CodeNotFound {
				if id, parseErr := types.ParseSnapshotID(reference); parseErr == nil {
					return writer.Delete(ctx, CollectionPins, pinKey(id, holder))
				}
			}
			return err
		}
		id, err := types.ParseSnapshotID(record.ID)
		if err != nil {
			return corrupt(err)
		}
		return writer.Delete(ctx, CollectionPins, pinKey(id, holder))
	})
	return errdefs.WithContext(err, errdefs.ContextInfo{
		Operation: "unpin snapshot",
		Entity:    reference,
		Phase:     "metadata",
		Action:    "check the snapshot name or ID and retry",
	})
}

// PinsFor returns every active durable pin on one snapshot ordered by holder.
func (s *Store) PinsFor(ctx context.Context, id types.SnapshotID) ([]types.SnapshotPin, error) {
	if s == nil || s.store == nil {
		return nil, errors.New("snapshot catalog is not configured")
	}
	if _, err := types.ParseSnapshotID(id.String()); err != nil {
		return nil, errdefs.New(errdefs.ClassInvalid, errdefs.CodeInvalidArgument, err)
	}
	var pins []types.SnapshotPin
	err := s.store.View(ctx, func(reader metadata.Reader) error {
		var err error
		pins, err = pinsForReader(ctx, reader, id)
		return err
	})
	return pins, errdefs.WithContext(err, errdefs.ContextInfo{
		Operation: "list snapshot pins",
		Entity:    id.String(),
		Phase:     "metadata",
		Action:    "inspect snapshot metadata",
	})
}

// ListPins returns every active durable pin across all snapshots, ordered by
// snapshot ID then holder.
func (s *Store) ListPins(ctx context.Context) ([]types.SnapshotPin, error) {
	if s == nil || s.store == nil {
		return nil, errors.New("snapshot catalog is not configured")
	}
	var pins []types.SnapshotPin
	err := s.store.View(ctx, func(reader metadata.Reader) error {
		pins = nil
		return reader.Scan(ctx, CollectionPins, func(key string, raw []byte) error {
			pin, err := decodePin(key, raw)
			if err != nil {
				return err
			}
			pins = append(pins, pin)
			return nil
		})
	})
	sortPins(pins)
	return pins, errdefs.WithContext(err, errdefs.ContextInfo{
		Operation: "list snapshot pins",
		Entity:    "",
		Phase:     "metadata",
		Action:    "inspect snapshot metadata",
	})
}

func pinsForReader(ctx context.Context, reader metadata.Reader, id types.SnapshotID) ([]types.SnapshotPin, error) {
	prefix := id.String() + pinKeySeparator
	var pins []types.SnapshotPin
	err := reader.Scan(ctx, CollectionPins, func(key string, raw []byte) error {
		if !strings.HasPrefix(key, prefix) {
			return nil
		}
		pin, err := decodePin(key, raw)
		if err != nil {
			return err
		}
		if pin.SnapshotID != id {
			return corrupt(fmt.Errorf("snapshot pin %q references %s instead of %s", key, pin.SnapshotID, id))
		}
		pins = append(pins, pin)
		return nil
	})
	sortPins(pins)
	return pins, err
}

func sortPins(pins []types.SnapshotPin) {
	slices.SortFunc(pins, func(left, right types.SnapshotPin) int {
		if order := strings.Compare(left.SnapshotID.String(), right.SnapshotID.String()); order != 0 {
			return order
		}
		return strings.Compare(left.Holder, right.Holder)
	})
}
