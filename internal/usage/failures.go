package usage

import (
	"time"

	bbolt "go.etcd.io/bbolt"

	"github.com/akz142857/Halro/internal/domain"
	"github.com/akz142857/Halro/internal/provider"
)

// The failed-request view. It answers a different question from QueryAttempts,
// and the difference is the whole reason it exists: an attempt row is one call
// to an upstream, and a request that failed one and then succeeded on the next
// target is not a failed request. Counting attempt failures where the summary
// card counts request failures is how a console ends up with two numbers for
// one thing.
//
// The source is the same RequestFinalized event the card's `request_errors`
// comes from, so the list and the figure above it cannot disagree. That also
// fixes what the list can never contain: a failure that returned before
// beginRequestRun — an invalid key, an unrouted model, a rate-limit refusal —
// wrote no ledger request and is absent from both.

type FailureQuery struct {
	BeforeSequence uint64
	Limit          int
	ProjectID      string
	// RequestID answers the question this list is most often opened with: a
	// caller reports an ID from a failed call and wants to know what happened
	// to it. Matched exactly, like the attempt list's, so a truncated or
	// mistyped ID returns nothing rather than a plausible neighbour.
	RequestID string
	// ProviderID, DeploymentID and ProviderModel describe an attempt, not a
	// request. A request matches when any of its attempts does — which
	// necessarily excludes every request that failed before reaching an
	// upstream, because those have no attempts to match. That is the honest
	// answer to "show me this deployment's failures" and not a gap: a budget
	// refusal did not happen at a deployment.
	ProviderID            string
	OfferingID            domain.ProviderOfferingID
	AccountRegionID       domain.ProviderRegionID
	ProviderFailureReason provider.FailureReason
	DeploymentID          string
	ProviderModel         string
	RequestedModel        string
	Start                 time.Time
	End                   time.Time
}

// FailureContext is the last failed attempt of a request, reduced to what
// explains it. It is absent — not blanked out — for a request that never made
// a failing upstream call, because rendering an empty provider context would
// report "the upstream did not answer" for a request that never asked.
type FailureContext struct {
	AttemptID     string `json:"attempt_id"`
	AttemptNumber int    `json:"attempt"`
	ErrorClass    string `json:"error_class,omitempty"`
	// The upstream's own status, under the name the log and the plan use for
	// it. The attempt row calls the same value http_status; here it is
	// qualified because a failed request also has a status of its own that the
	// caller saw, and the two are not the same number.
	ProviderStatus  int                       `json:"provider_status,omitempty"`
	ProviderID      string                    `json:"provider_id,omitempty"`
	OfferingID      domain.ProviderOfferingID `json:"offering_id,omitempty"`
	ProfileID       domain.ProviderProfileID  `json:"profile_id,omitempty"`
	AccountRegionID domain.ProviderRegionID   `json:"account_region_id,omitempty"`
	DeploymentID    string                    `json:"deployment_id,omitempty"`
	ProviderModel   string                    `json:"provider_model,omitempty"`
	// What goes on a ticket to the upstream. Absent on an attempt recorded
	// before these were kept, and absent when the upstream named none — the
	// console distinguishes the two by the attempt's own age rather than by
	// filling either with a placeholder.
	ProviderCode             string                 `json:"provider_code,omitempty"`
	ProviderFailureReason    provider.FailureReason `json:"provider_failure_reason,omitempty"`
	ProviderRequestID        string                 `json:"provider_request_id,omitempty"`
	FailurePhase             string                 `json:"failure_phase,omitempty"`
	Retryable                bool                   `json:"retryable,omitempty"`
	Ambiguous                bool                   `json:"ambiguous,omitempty"`
	FailureSemanticsRecorded bool                   `json:"failure_semantics_recorded,omitempty"`
	CompletedAt              time.Time              `json:"completed_at"`
}

type RequestFailure struct {
	RequestID      string `json:"request_id"`
	ProjectID      string `json:"project_id"`
	KeyID          string `json:"key_id,omitempty"`
	RequestedModel string `json:"requested_model,omitempty"`
	// Outcome is the ledger's own terminal state, not a rendered category.
	// Which of them count as a policy rejection is a question the console
	// answers for a reader; the record answers what happened.
	Outcome     string          `json:"outcome"`
	Sequence    uint64          `json:"sequence"`
	AcceptedAt  time.Time       `json:"accepted_at"`
	CompletedAt time.Time       `json:"completed_at"`
	Attempts    int64           `json:"attempts"`
	Fallbacks   int64           `json:"fallbacks"`
	LastFailure *FailureContext `json:"last_failure,omitempty"`
}

type FailurePage struct {
	Failures   []RequestFailure
	NextCursor string
}

// QueryFailedRequests pages the requests the ledger recorded as anything other
// than a success, newest first.
func (a *Aggregate) QueryFailedRequests(query FailureQuery) (FailurePage, error) {
	if query.Limit < 1 || query.Limit > 100 {
		return FailurePage{}, invalidQuery("usage page limit must be between 1 and 100")
	}
	if query.AccountRegionID != domain.RegionNone && query.AccountRegionID != domain.RegionCN && query.AccountRegionID != domain.RegionGlobal {
		return FailurePage{}, invalidQuery("usage account region is invalid")
	}
	if !query.ProviderFailureReason.Valid() {
		return FailurePage{}, invalidQuery("usage provider failure reason is invalid")
	}
	if err := a.Flush(); err != nil {
		return FailurePage{}, err
	}
	// The failed index holds only the requests that did not succeed, newest
	// first, so the default view reads a page and stops. A filter on attempt
	// fields reads each candidate's attempts through the request index; the
	// scan budget bounds what one page may examine either way.
	capacity := query.Limit + 1
	if query.RequestID != "" {
		capacity = 1
	}
	page := FailurePage{Failures: make([]RequestFailure, 0, capacity)}
	err := a.history.db.View(func(tx *bbolt.Tx) error {
		consider := func(summary RequestSummary) error {
			if !summaryMatches(summary, query) {
				return nil
			}
			attempts, err := a.history.requestAttempts(tx, summary.RequestID)
			if err != nil || !attemptsMatch(attempts, query) {
				return err
			}
			page.Failures = append(page.Failures, RequestFailure{
				RequestID: summary.RequestID, ProjectID: summary.ProjectID, KeyID: summary.KeyID,
				RequestedModel: summary.RequestedModel, Outcome: summary.Outcome,
				Sequence: summary.Sequence, AcceptedAt: summary.AcceptedAt,
				CompletedAt: summary.CompletedAt, Attempts: summary.Attempts,
				Fallbacks: summary.Fallbacks, LastFailure: lastFailure(attempts),
			})
			return nil
		}
		if query.RequestID != "" {
			summary, found, err := a.history.summaryByID(tx, query.RequestID)
			if err != nil || !found || query.BeforeSequence != 0 && summary.Sequence >= query.BeforeSequence {
				return err
			}
			indexed := tx.Bucket(historyFailed).Get(sequenceKey(summary.Sequence)) != nil
			if indexed != (summary.Outcome != "success") {
				return a.history.tampered()
			}
			return consider(summary)
		}
		scanned := 0
		return walkSequencesBackward(tx.Bucket(historyFailed), query.BeforeSequence, func(sequence uint64, _ []byte) error {
			scanned++
			summary, err := a.history.summaryAt(tx, sequence)
			if err != nil {
				return err
			}
			if summary.Outcome == "success" {
				return a.history.tampered()
			}
			if err := consider(summary); err != nil {
				return err
			}
			if len(page.Failures) > query.Limit {
				page.Failures = page.Failures[:query.Limit]
				page.NextCursor = EncodeCursor(page.Failures[query.Limit-1].Sequence)
				return errStopWalk
			}
			if scanned >= historyScanBudget {
				page.NextCursor = EncodeCursor(sequence)
				return errStopWalk
			}
			return nil
		})
	})
	if err != nil {
		return FailurePage{}, err
	}
	return page, nil
}

func summaryMatches(summary RequestSummary, query FailureQuery) bool {
	return summary.Outcome != "" && summary.Outcome != "success" &&
		!(query.ProjectID != "" && summary.ProjectID != query.ProjectID ||
			query.RequestID != "" && summary.RequestID != query.RequestID ||
			query.RequestedModel != "" && summary.RequestedModel != query.RequestedModel ||
			!query.Start.IsZero() && summary.CompletedAt.Before(query.Start) ||
			!query.End.IsZero() && !summary.CompletedAt.Before(query.End))
}

func attemptFiltered(query FailureQuery) bool {
	return query.ProviderID != "" || query.OfferingID != "" || query.AccountRegionID != "" ||
		query.ProviderFailureReason != "" || query.DeploymentID != "" || query.ProviderModel != ""
}

// attemptsMatch applies the attempt-scoped filters. A query that names none of
// them keeps every request, including the ones with no attempts at all — which
// is what makes the unfiltered list add up to the summary card's count.
func attemptsMatch(attempts []AttemptEvent, query FailureQuery) bool {
	if !attemptFiltered(query) {
		return true
	}
	for _, attempt := range attempts {
		if query.ProviderID != "" && attempt.ProviderID != query.ProviderID ||
			query.OfferingID != "" && attempt.OfferingID != query.OfferingID ||
			query.AccountRegionID != "" && attempt.AccountRegionID != query.AccountRegionID ||
			query.ProviderFailureReason != "" && attempt.ProviderFailureReason != query.ProviderFailureReason ||
			query.DeploymentID != "" && attempt.DeploymentID != query.DeploymentID ||
			query.ProviderModel != "" && attempt.ProviderModel != query.ProviderModel {
			continue
		}
		return true
	}
	return false
}

// lastFailure is the final unsuccessful attempt of the request, which is the
// one that decided the outcome — when there is one.
//
// A request can fail after its last attempt succeeded: the upstream answered,
// and the answer could not be put on the wire (outbound redaction refused it,
// or the renderer could not carry it). The attempt is settled as success before
// that verdict is reached, so the chain ends in a success while the request is
// finalized as provider_error.
//
// Nothing on the chain explains that request. Walking back to an earlier failed
// attempt hands the operator the provider_request_id of a call that worked, and
// they take it to the upstream and ask about a successful request — which is the
// same defect the terminal ERROR log was fixed for, on the other side of the
// same event stream. So a chain that ends in success carries no provider
// context at all, exactly like a request that never reached an upstream.
func lastFailure(attempts []AttemptEvent) *FailureContext {
	if len(attempts) == 0 || attempts[len(attempts)-1].Status == "success" {
		return nil
	}
	attempt := attempts[len(attempts)-1]
	return &FailureContext{
		AttemptID: attempt.AttemptID, AttemptNumber: attempt.AttemptNumber,
		ErrorClass: attempt.ErrorClass, ProviderStatus: attempt.HTTPStatus,
		ProviderID: attempt.ProviderID, DeploymentID: attempt.DeploymentID,
		OfferingID: attempt.OfferingID, ProfileID: attempt.ProfileID,
		AccountRegionID: attempt.AccountRegionID, ProviderModel: attempt.ProviderModel,
		ProviderCode: attempt.ProviderCode, ProviderFailureReason: attempt.ProviderFailureReason,
		ProviderRequestID: attempt.ProviderRequestID, FailurePhase: attempt.FailurePhase,
		Retryable: attempt.Retryable, Ambiguous: attempt.Ambiguous,
		FailureSemanticsRecorded: attempt.FailureSemanticsRecorded, CompletedAt: attempt.CompletedAt,
	}
}
