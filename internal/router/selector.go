package router

import (
	"context"
	"errors"
	"sort"
	"sync"

	"tessera/internal/store"
)

var (
	ErrNoConnectedAccounts = errors.New("no Google Drive accounts connected yet")
	ErrInsufficientQuota   = errors.New("no connected Google Drive account has enough free storage for this file")
)

// Selector coordinates account selection and concurrent in-flight byte reservations.
type Selector struct {
	store    *store.Store
	mu       sync.Mutex
	inFlight map[string]int64
}

func NewSelector(st *store.Store) *Selector {
	return &Selector{
		store:    st,
		inFlight: make(map[string]int64),
	}
}

// Select chooses an eligible Google Drive account for sizeBytes using either targetAccountID
// or the active routing policy ("most_available", "round_robin", or "priority"), and reserves
// sizeBytes until the returned release callback is invoked.
func (sel *Selector) Select(ctx context.Context, sizeBytes int64, targetAccountID string) (*store.DriveAccount, func(), error) {
	accounts, err := sel.store.ListDriveAccounts(ctx)
	if err != nil {
		return nil, nil, err
	}
	active := make([]store.DriveAccount, 0, len(accounts))
	for _, acc := range accounts {
		if acc.Status == "active" {
			active = append(active, acc)
		}
	}
	if len(active) == 0 {
		return nil, nil, ErrNoConnectedAccounts
	}

	policy, err := sel.store.GetRoutingPolicy(ctx)
	if err != nil {
		return nil, nil, err
	}

	sel.mu.Lock()
	defer sel.mu.Unlock()

	type candidate struct {
		acc       store.DriveAccount
		effective *int64 // nil means unlimited quota
	}

	var eligible []candidate
	for _, acc := range active {
		if targetAccountID != "" && acc.ID != targetAccountID {
			continue
		}
		reserved := sel.inFlight[acc.ID]
		if acc.AvailableBytes == nil {
			eligible = append(eligible, candidate{acc: acc, effective: nil})
			continue
		}
		eff := *acc.AvailableBytes - reserved
		if eff >= sizeBytes {
			v := eff
			eligible = append(eligible, candidate{acc: acc, effective: &v})
		}
	}

	if len(eligible) == 0 {
		return nil, nil, ErrInsufficientQuota
	}

	var chosen store.DriveAccount
	if targetAccountID != "" {
		chosen = eligible[0].acc
	} else {
		switch policy.Mode {
		case "priority":
			// ListDriveAccounts is already ordered by sort_priority ASC, created_at ASC
			chosen = eligible[0].acc
		case "round_robin":
			cursor, _ := sel.store.NextRoundRobinCursor(ctx)
			chosen = eligible[cursor%len(eligible)].acc
		default: // "most_available"
			sort.SliceStable(eligible, func(i, j int) bool {
				if eligible[i].effective == nil && eligible[j].effective == nil {
					return eligible[i].acc.SortPriority < eligible[j].acc.SortPriority
				}
				if eligible[i].effective == nil {
					return true
				}
				if eligible[j].effective == nil {
					return false
				}
				return *eligible[i].effective > *eligible[j].effective
			})
			chosen = eligible[0].acc
		}
	}

	if sizeBytes > 0 {
		sel.inFlight[chosen.ID] += sizeBytes
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			if sizeBytes <= 0 {
				return
			}
			sel.mu.Lock()
			sel.inFlight[chosen.ID] -= sizeBytes
			if sel.inFlight[chosen.ID] <= 0 {
				delete(sel.inFlight, chosen.ID)
			}
			sel.mu.Unlock()
		})
	}
	return &chosen, release, nil
}
