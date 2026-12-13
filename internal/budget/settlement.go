package budget

import (
	"math"

	"github.com/akz142857/Halro/internal/ledger"
)

// A provider can report more than was reserved. Refuse an unrepresentable
// sum before writing any frames, including when two distinct requests settle
// concurrently. Like admission, only hold the settlement lock for the decision.
// A value in both the live balance and the pending sum can only overestimate
// the required headroom during the short interval after local apply.
func (m *Manager) holdSettlement(e ledger.Event) (func(), error) {
	project := m.projectAdmission(e.ProjectID)
	project.settlementMu.Lock()
	defer project.settlementMu.Unlock()
	key := ledger.BalanceKey{ProjectID: e.ProjectID, PeriodID: e.PeriodID, TimezoneVersion: e.PeriodTimezoneVersion}
	live := m.state.Balance(e.ProjectID, e.PeriodID, e.PeriodTimezoneVersion)
	pending := project.settling[key]
	amount := int64(0)
	if e.CommittedMicrosUSD != nil {
		amount = *e.CommittedMicrosUSD
	}
	fits := func(current, held, add int64) bool { return add >= 0 && add <= math.MaxInt64-current-held }
	if !fits(live.CommittedMicrosUSD, pending.CommittedMicrosUSD, amount) ||
		!fits(live.InputTokens, pending.InputTokens, e.ProviderInputTokens) ||
		!fits(live.OutputTokens, pending.OutputTokens, e.ProviderOutputTokens) {
		return nil, ErrInvalidAmount
	}
	if e.RunID != "" {
		run, ok, err := m.state.Run(e.RunID)
		if err != nil {
			return nil, err
		}
		if !ok || !fits(run.CommittedMicrosUSD, project.runSettling[e.RunID], amount) {
			return nil, ErrInvalidAmount
		}
		if project.runSettling == nil {
			project.runSettling = make(map[string]int64)
		}
		project.runSettling[e.RunID] += amount
	}
	if project.settling == nil {
		project.settling = make(map[ledger.BalanceKey]ledger.Balance)
	}
	pending.CommittedMicrosUSD += amount
	pending.InputTokens += e.ProviderInputTokens
	pending.OutputTokens += e.ProviderOutputTokens
	project.settling[key] = pending
	return func() {
		project.settlementMu.Lock()
		defer project.settlementMu.Unlock()
		next := project.settling[key]
		next.CommittedMicrosUSD -= amount
		next.InputTokens -= e.ProviderInputTokens
		next.OutputTokens -= e.ProviderOutputTokens
		if next == (ledger.Balance{}) {
			delete(project.settling, key)
		} else {
			project.settling[key] = next
		}
		if e.RunID != "" {
			project.runSettling[e.RunID] -= amount
			if project.runSettling[e.RunID] == 0 {
				delete(project.runSettling, e.RunID)
			}
		}
	}, nil
}
