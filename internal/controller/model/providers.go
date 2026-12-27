package model

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Provider-walled signal. A host reports, per provider (claude, codex),
// which of its account slots can currently run work; the controller keeps the
// report and judges one state per host and provider: walled, ok or unknown.
// The signal is read-only advice: placement, leases, seats and account
// rotation never consult it. Nothing here carries an email, a token or a
// credential path: a slot is an opaque label such as acct-04.

// SchemaProviders is the PUT /v1/hosts/{hid}/providers body schema.
const SchemaProviders = "fleet.providers.v1"

// Provider names a report may carry; the order is the order views list them.
var ProviderNames = []string{"claude", "codex"}

// Judged states of one host and provider.
const (
	ProviderWalled  = "walled"
	ProviderOK      = "ok"
	ProviderUnknown = "unknown"
)

// Slot states a reporter may send.
const (
	SlotOK          = "OK"
	SlotWalled      = "WALLED"
	SlotStale       = "STALE"
	SlotNotLoggedIn = "NOT_LOGGED_IN"
	SlotUnknown     = "UNKNOWN"
)

// ProvidersFreshFor is how long a provider block counts as a current reading
// of its slots: the LabelsFreshFor family (three 60 s report cycles), measured
// from the controller's receive time of the block, not the host's clock. An
// older block says unknown. It never ages out an active handoff.
const ProvidersFreshFor = LabelsFreshFor

// Bounds on one report and on what the controller keeps.
const (
	maxProviderSlots    = 16
	maxProviderHandoffs = 16
	maxStoredHandoffs   = 64
	providerClockSkew   = time.Minute
	maxResetEpoch       = 4102444800 // 2100-01-01
)

var (
	providerLabelRE  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	providerReasonRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,63}$`)
	// providerAccountRE is the account label shape: the reason-token
	// shape, which has no @ and so can never be an email.
	providerAccountRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,63}$`)
)

// ErrBadProviders wraps every report validation failure; the message is safe
// to return to the caller and never echoes the offending value.
var ErrBadProviders = errors.New("bad providers report")

func badProviders(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrBadProviders, fmt.Sprintf(format, a...))
}

// ProviderSlot is one account slot as its host read it.
type ProviderSlot struct {
	Slot       string    `json:"slot"`
	State      string    `json:"state"`
	Reason     string    `json:"reason,omitempty"`
	ResetEpoch *int64    `json:"reset_epoch"`
	ObservedAt time.Time `json:"observed_at"`
	// Account is an optional opaque label of the account this home runs as
	//. Slots of different hosts that share an account carry the same
	// label; a report without it behaves exactly as before. Never an email.
	Account string `json:"account,omitempty"`
}

// ProviderHandoff is an early wall input, a FLEET_CODEX_HANDOFF_REQUEST row
// with a reason such as usage_limit.
type ProviderHandoff struct {
	ID         string    `json:"id"`
	Reason     string    `json:"reason,omitempty"`
	ResetEpoch *int64    `json:"reset_epoch"`
	ObservedAt time.Time `json:"observed_at"`
	// Account is the optional account label the handoff concerns.
	Account string `json:"account,omitempty"`
}

// ProviderBlock is one provider's part of a report.
type ProviderBlock struct {
	Slots    []ProviderSlot    `json:"slots"`
	Handoffs []ProviderHandoff `json:"handoffs"`
}

// ProvidersBody is the PUT /v1/hosts/{hid}/providers body.
type ProvidersBody struct {
	Schema     string                   `json:"schema"`
	Host       string                   `json:"host,omitempty"`
	ObservedAt time.Time                `json:"observed_at"`
	Providers  map[string]ProviderBlock `json:"providers"`
}

// ProviderRecord is what the controller keeps for one host and provider.
// Slots are the latest block as sent. Handoffs are retained server-side: a
// later report that omits one does not drop it. LastOKAt is the newest
// observed_at of any OK slot ever received for this provider; a handoff is
// cleared exactly when LastOKAt is later than the handoff's observed_at, so a
// host that keeps re-sending an already-cleared handoff cannot revive it.
type ProviderRecord struct {
	Slots      []ProviderSlot    `json:"slots"`
	Handoffs   []ProviderHandoff `json:"handoffs"`
	LastOKAt   *time.Time        `json:"last_ok_at,omitempty"`
	ReceivedAt time.Time         `json:"received_at"`
}

// ProvidersRecord is one host's stored provider state.
type ProvidersRecord struct {
	ReceivedAt time.Time                 `json:"received_at"`
	ObservedAt time.Time                 `json:"observed_at"`
	Providers  map[string]ProviderRecord `json:"providers"`
}

// ProviderStore is the optional store side of the signal: a Store that
// implements it accepts reports and lets the read routes show the states.
// AllProviders is a read and must stay free of writes.
type ProviderStore interface {
	PutProviders(ctx context.Context, hid string, body ProvidersBody, now time.Time) error
	AllProviders(ctx context.Context) (map[string]ProvidersRecord, error)
}

// ProviderJudgment is the judged state of one host and provider.
type ProviderJudgment struct {
	State  string
	Reason string
	Since  *time.Time // oldest evidence in force; walled only
	Until  *time.Time // when the wall is known to end; nil when unknown; walled only
}

func validProviderName(n string) bool {
	for _, p := range ProviderNames {
		if p == n {
			return true
		}
	}
	return false
}

// ValidProviderName reports whether n is claude or codex.
func ValidProviderName(n string) bool { return validProviderName(n) }

func validSlotState(s string) bool {
	switch s {
	case SlotOK, SlotWalled, SlotStale, SlotNotLoggedIn, SlotUnknown:
		return true
	}
	return false
}

func checkLabel(kind, v string) error {
	if strings.Contains(v, "@") {
		return badProviders("%s must not contain @ (an account address is never a label)", kind)
	}
	if !providerLabelRE.MatchString(v) {
		return badProviders("%s must match %s", kind, providerLabelRE)
	}
	return nil
}

func checkReason(v string) error {
	if v != "" && !providerReasonRE.MatchString(v) {
		return badProviders("reason must be a short token matching %s", providerReasonRE)
	}
	return nil
}

// checkAccount validates the optional account label: empty, or a short
// lowercase token. An address is refused by name and the value is not echoed.
func checkAccount(v string) error {
	if v == "" {
		return nil
	}
	if strings.Contains(v, "@") {
		return badProviders("account must not contain @ (an account address is never a label)")
	}
	if !providerAccountRE.MatchString(v) {
		return badProviders("account must be empty or match %s", providerAccountRE)
	}
	return nil
}

func checkEpoch(e *int64) error {
	if e != nil && (*e <= 0 || *e > maxResetEpoch) {
		return badProviders("reset_epoch must be null or Unix seconds in (0, %d]", maxResetEpoch)
	}
	return nil
}

func checkObserved(t, now time.Time) error {
	if t.IsZero() {
		return badProviders("observed_at is required")
	}
	if t.After(now.Add(providerClockSkew)) {
		return badProviders("observed_at is in the future")
	}
	return nil
}

// Validate checks a report against the path host and the controller clock.
func (b ProvidersBody) Validate(hid string, now time.Time) error {
	if b.Schema != SchemaProviders {
		return badProviders("schema must be %s", SchemaProviders)
	}
	if b.Host != "" && b.Host != hid {
		return badProviders("host does not match path")
	}
	if err := checkObserved(b.ObservedAt, now); err != nil {
		return err
	}
	if len(b.Providers) == 0 {
		return badProviders("providers must name at least one provider")
	}
	for name, blk := range b.Providers {
		if !validProviderName(name) {
			return badProviders("unknown provider (want one of %s)", strings.Join(ProviderNames, ", "))
		}
		if len(blk.Slots) > maxProviderSlots || len(blk.Handoffs) > maxProviderHandoffs {
			return badProviders("too many slots or handoffs for %s", name)
		}
		seen := map[string]bool{}
		for _, sl := range blk.Slots {
			if err := checkLabel("slot", sl.Slot); err != nil {
				return err
			}
			if seen[sl.Slot] {
				return badProviders("duplicate slot label")
			}
			seen[sl.Slot] = true
			if !validSlotState(sl.State) {
				return badProviders("slot state must be OK, WALLED, STALE, NOT_LOGGED_IN or UNKNOWN")
			}
			if err := checkReason(sl.Reason); err != nil {
				return err
			}
			if err := checkAccount(sl.Account); err != nil {
				return err
			}
			if err := checkEpoch(sl.ResetEpoch); err != nil {
				return err
			}
			if err := checkObserved(sl.ObservedAt, now); err != nil {
				return err
			}
		}
		seen = map[string]bool{}
		for _, h := range blk.Handoffs {
			if err := checkLabel("handoff id", h.ID); err != nil {
				return err
			}
			if seen[h.ID] {
				return badProviders("duplicate handoff id")
			}
			seen[h.ID] = true
			if err := checkReason(h.Reason); err != nil {
				return err
			}
			if err := checkAccount(h.Account); err != nil {
				return err
			}
			if err := checkEpoch(h.ResetEpoch); err != nil {
				return err
			}
			if err := checkObserved(h.ObservedAt, now); err != nil {
				return err
			}
		}
	}
	return nil
}

// handoffActive is the one rule for "this handoff still counts": its reset, if
// any, has not passed, and no OK slot read later than the handoff exists.
// A handoff with no reset ends only by that later OK read; elapsed time,
// report age and omission never end it.
func handoffActive(h ProviderHandoff, lastOK *time.Time, now time.Time) bool {
	if h.ResetEpoch != nil && !now.Before(time.Unix(*h.ResetEpoch, 0)) {
		return false
	}
	if lastOK != nil && lastOK.After(h.ObservedAt) {
		return false
	}
	return true
}

// MergeProviders folds one validated report into the stored record (nil when
// the host never reported). A provider the report names gets its slots
// replaced and its handoffs merged by id; a provider it omits is kept as it
// was. Handoffs that are no longer active are dropped here, at write time;
// the judgment recomputes activity on every read, so a dropped row and a
// still-stored inactive row read the same.
func MergeProviders(prev *ProvidersRecord, body ProvidersBody, now time.Time) ProvidersRecord {
	out := ProvidersRecord{ReceivedAt: now.UTC(), ObservedAt: body.ObservedAt.UTC(), Providers: map[string]ProviderRecord{}}
	if prev != nil {
		for k, v := range prev.Providers {
			out.Providers[k] = v
		}
	}
	for name, blk := range body.Providers {
		rec := out.Providers[name]
		rec.Slots = append([]ProviderSlot{}, blk.Slots...)
		rec.ReceivedAt = now.UTC()
		for _, sl := range blk.Slots {
			if sl.State == SlotOK && (rec.LastOKAt == nil || sl.ObservedAt.After(*rec.LastOKAt)) {
				t := sl.ObservedAt.UTC()
				rec.LastOKAt = &t
			}
		}
		byID := map[string]ProviderHandoff{}
		for _, h := range rec.Handoffs {
			byID[h.ID] = h
		}
		for _, h := range blk.Handoffs {
			byID[h.ID] = h
		}
		kept := make([]ProviderHandoff, 0, len(byID))
		for _, h := range byID {
			if handoffActive(h, rec.LastOKAt, now) {
				kept = append(kept, h)
			}
		}
		sort.Slice(kept, func(i, j int) bool {
			if !kept[i].ObservedAt.Equal(kept[j].ObservedAt) {
				return kept[i].ObservedAt.After(kept[j].ObservedAt) // newest first
			}
			return kept[i].ID < kept[j].ID
		})
		if len(kept) > maxStoredHandoffs {
			kept = kept[:maxStoredHandoffs] // oldest evidence goes first; the wall stays while any newer row is active
		}
		rec.Handoffs = kept
		out.Providers[name] = rec
	}
	return out
}

// JudgeProvider is the one place a provider's state is decided. rec is nil
// when the host never reported that provider.
//
//   - walled on positive evidence only: an active handoff, or at least one
//     slot with every slot WALLED, STALE or NOT_LOGGED_IN (a STALE or
//     NOT_LOGGED_IN slot is unusable, never headroom) in a fresh block.
//   - ok: a fresh block with at least one OK slot and no active handoff.
//   - unknown: no report, an empty block, only UNKNOWN (or mixed WALLED and
//     UNKNOWN) slots, or a block older than ProvidersFreshFor. Unknown is not
//     a wall and must never demote a host.
//
// An active handoff decides before freshness is looked at: a null-reset
// handoff cannot age out.
func JudgeProvider(rec *ProviderRecord, now time.Time) ProviderJudgment {
	if rec == nil {
		return ProviderJudgment{State: ProviderUnknown, Reason: "no report"}
	}
	var since *time.Time
	var until *time.Time
	nulls, active := false, 0
	var latestReset int64
	for _, h := range rec.Handoffs {
		if !handoffActive(h, rec.LastOKAt, now) {
			continue
		}
		active++
		if since == nil || h.ObservedAt.Before(*since) {
			t := h.ObservedAt.UTC()
			since = &t
		}
		if h.ResetEpoch == nil {
			nulls = true
		} else if *h.ResetEpoch > latestReset {
			latestReset = *h.ResetEpoch
		}
	}
	if active > 0 {
		if !nulls {
			t := time.Unix(latestReset, 0).UTC()
			until = &t
		}
		return ProviderJudgment{State: ProviderWalled, Reason: fmt.Sprintf("%d active handoff(s)", active), Since: since, Until: until}
	}
	if age := now.Sub(rec.ReceivedAt); age > ProvidersFreshFor {
		return ProviderJudgment{State: ProviderUnknown, Reason: "report stale " + age.Round(time.Second).String()}
	}
	if len(rec.Slots) == 0 {
		return ProviderJudgment{State: ProviderUnknown, Reason: "empty provider block"}
	}
	n := map[string]int{}
	allReset := true
	var minReset int64
	for _, sl := range rec.Slots {
		n[sl.State]++
		if since == nil || sl.ObservedAt.Before(*since) {
			t := sl.ObservedAt.UTC()
			since = &t
		}
		if sl.State != SlotWalled || sl.ResetEpoch == nil {
			allReset = false
		} else if minReset == 0 || *sl.ResetEpoch < minReset {
			minReset = *sl.ResetEpoch
		}
	}
	if n[SlotOK] > 0 {
		return ProviderJudgment{State: ProviderOK, Reason: fmt.Sprintf("%d of %d slots ok", n[SlotOK], len(rec.Slots))}
	}
	if n[SlotUnknown] > 0 {
		return ProviderJudgment{State: ProviderUnknown, Reason: "no slot ok and some slot unknown"}
	}
	if allReset {
		t := time.Unix(minReset, 0).UTC()
		until = &t
	}
	return ProviderJudgment{
		State:  ProviderWalled,
		Reason: fmt.Sprintf("all %d slots unusable (walled %d, stale %d, not logged in %d)", len(rec.Slots), n[SlotWalled], n[SlotStale], n[SlotNotLoggedIn]),
		Since:  since, Until: until,
	}
}
