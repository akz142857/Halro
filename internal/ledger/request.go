package ledger

import (
	"errors"
	"fmt"
	"sort"
)

// Keep only the identity needed to finish an interrupted request. No payload,
// token counts or rates are copied here. The reservation owns the price.
type requestAttribution struct {
	WorkUnitID, RunID, ProjectID, KeyID, RequestedModel string
	PeriodID, PeriodTimezone                            string
	PeriodTimezoneVersion                               uint64
	PeriodStartMicros, PeriodEndMicros                  int64
	Pending                                             int
	Finalized                                           bool
	LastOutcome                                         string
}

func requestIdentity(e Event) requestAttribution {
	return requestAttribution{WorkUnitID: e.WorkUnitID, RunID: e.RunID, ProjectID: e.ProjectID, KeyID: e.KeyID, RequestedModel: e.RequestedModel,
		PeriodID: e.PeriodID, PeriodTimezone: e.PeriodTimezone, PeriodTimezoneVersion: e.PeriodTimezoneVersion, PeriodStartMicros: e.PeriodStartMicros, PeriodEndMicros: e.PeriodEndMicros}
}

func (s *State) trackRequest(e Event) {
	r, ok := s.requestRuns[e.RequestID]
	if !ok {
		// Older WALs can begin at an unattributed reservation. Rebuild
		// its identity during replay only. CheckTransition still requires
		// acceptance before a new reservation can be appended.
		if e.Kind != EventReservationCreated || e.RunID != "" {
			return
		}
		r = requestIdentity(e)
	}
	switch e.Kind {
	case EventReservationCreated:
		r.Pending++
	case EventAttemptSettled:
		if r.Pending > 0 {
			r.Pending--
		}
		r.LastOutcome = e.Outcome
	case EventRequestFinalized:
		r.Finalized = true
	default:
		return
	}
	// Older writers could finalize before recovery settled the attempt.
	// Retain the attribution until the last lease is released on replay.
	if r.Pending != 0 || !(r.Finalized || e.CompleteResourceRequest) {
		s.requestRuns[e.RequestID] = r
		return
	}
	if r.WorkUnitID != "" {
		delete(s.activeByWorkUnit[r.WorkUnitID], e.RequestID)
		if len(s.activeByWorkUnit[r.WorkUnitID]) == 0 {
			delete(s.activeByWorkUnit, r.WorkUnitID)
		}
	}
	delete(s.requestRuns, e.RequestID)
}

// UnfinishedRequests is called at startup after lease recovery. A retained
// asynchronous job still has a lease and owns its own terminal event.
func (s *State) UnfinishedRequests() []Event {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var result []Event
	for id, r := range s.requestRuns {
		if r.Pending != 0 || r.Finalized {
			continue
		}
		result = append(result, Event{RequestID: id, ProjectID: r.ProjectID, KeyID: r.KeyID, RequestedModel: r.RequestedModel, WorkUnitID: r.WorkUnitID, RunID: r.RunID,
			PeriodID: r.PeriodID, PeriodTimezone: r.PeriodTimezone, PeriodTimezoneVersion: r.PeriodTimezoneVersion, PeriodStartMicros: r.PeriodStartMicros, PeriodEndMicros: r.PeriodEndMicros, Outcome: r.LastOutcome})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].RequestID < result[j].RequestID })
	return result
}

// CheckTransition validates a proposed write while the caller holds its
// request lock through local apply. A paired final must close the last lease.
func (s *State) CheckTransition(e Event, paired bool) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	r, ok := s.requestRuns[e.RequestID]
	if e.Kind == EventRequestAccepted {
		if ok {
			return errors.New("request already accepted")
		}
		return nil
	}
	if !ok {
		return errors.New("request is not open")
	}
	expected := requestIdentity(e)
	expected.Pending, expected.Finalized, expected.LastOutcome = r.Pending, r.Finalized, r.LastOutcome
	if expected != r {
		return errors.New("request identity changed")
	}
	if r.Finalized && e.Kind != EventAttemptSettled {
		return errors.New("request already finalized")
	}
	lease, exists := s.reservations[e.AttemptID]
	switch e.Kind {
	case EventRequestFinalized:
		if r.Pending != 0 {
			return errors.New("request has pending attempts")
		}
	case EventReservationCreated:
		if exists {
			return errors.New("attempt already reserved")
		}
	case EventAttemptStarted, EventAttemptSettled:
		if !exists || lease.Lease.RequestID != e.RequestID || lease.Lease.KeyID != e.KeyID {
			return errors.New("attempt has no matching reservation")
		}
		if e.AttemptNumber != lease.Lease.AttemptNumber || e.RetryCount != lease.Lease.RetryCount || e.FallbackCount != lease.Lease.FallbackCount {
			return errors.New("attempt attribution changed")
		}
		if e.Kind == EventAttemptStarted {
			if lease.Started {
				return errors.New("attempt already started")
			}
			return lease.checkProvider(e)
		}
		if (paired || e.CompleteResourceRequest) && r.Pending != 1 {
			return errors.New("request has other pending attempts")
		}
		if !lease.Started && (e.Outcome == "success" || e.ProviderInputTokens != 0 || e.ProviderOutputTokens != 0 || e.VideoSeconds != 0 || (e.CommittedMicrosUSD != nil && *e.CommittedMicrosUSD != 0)) {
			return errors.New("cannot charge an unstarted attempt")
		}
		if lease.Lease.ProviderResourceID != e.ProviderResourceID || lease.Lease.FixedFeeExempt != e.FixedFeeExempt || lease.Lease.LeaseMode != e.LeaseMode || (lease.Lease.PriceSnapshot == nil) != (e.PriceSnapshot == nil) {
			return errors.New("settlement changed reservation terms")
		}
		return lease.checkProvider(e)
	}
	return nil
}

func (reservation attemptReservation) checkProvider(event Event) error {
	if event.RouteID != reservation.Lease.RouteID ||
		event.DeploymentID != reservation.Lease.DeploymentID ||
		event.ProviderID != reservation.Lease.ProviderID ||
		event.OfferingID != reservation.Lease.OfferingID ||
		event.ProfileID != reservation.Lease.ProfileID ||
		event.AccountRegionID != reservation.Lease.AccountRegionID ||
		event.ProviderModel != reservation.Lease.ProviderModel ||
		event.ProviderPrimitive != reservation.Lease.ProviderPrimitive {
		return fmt.Errorf("attempt %q settlement changed provider attribution", event.AttemptID)
	}
	if event.Kind == EventAttemptSettled && reservation.Lease.PriceSnapshot != nil {
		if event.PriceSnapshot == nil || !samePriceSnapshot(*reservation.Lease.PriceSnapshot, *event.PriceSnapshot) {
			return fmt.Errorf("attempt %q settlement changed its price snapshot", event.AttemptID)
		}
		if event.LeaseMode != reservation.Lease.LeaseMode {
			return fmt.Errorf("attempt %q settlement changed its lease mode", event.AttemptID)
		}
	}
	return nil
}
