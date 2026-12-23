package api

import (
	"net/http"

	"idp-cmi/internal/authorization"
)

// writeOutcome is how a request to write memory ended: the label outcome of idp_cmi_memory_writes_total.
type writeOutcome int

const (
	writeStored      writeOutcome = iota
	writeFlagged                  // stored, and quarantined by the injection scan
	writeQuota                    // refused: the scope or the tenant is full
	writeRateLimited              // refused: the principal writes too fast
	writeRejected                 // refused for any other reason of the request or its caller (4xx)
	writeFailed                   // the service's own failure (5xx)
)

var writeOutcomeNames = [...]string{writeStored: "stored", writeFlagged: "flagged", writeQuota: "quota", writeRateLimited: "rate_limited", writeRejected: "rejected", writeFailed: "failed"}

// exportWriteOutcomes puts every outcome at 0. A series that appears with its first count begins at 1, and rate() and increase() see nothing
// in that: the first writes of a process would be missing from every alert.
func (a *API) exportWriteOutcomes() {
	for _, name := range writeOutcomeNames {
		a.writes.Add(0, name)
	}
}

func (a *API) countWrite(o writeOutcome) {
	if a.writes != nil {
		a.writes.Inc(writeOutcomeNames[o])
	}
}

// outcomeOf is the outcome of a write that was answered with err (nil: it was stored).
func outcomeOf(err error, flagged bool) writeOutcome {
	if err == nil {
		if flagged {
			return writeFlagged
		}
		return writeStored
	}
	switch pb := problemOf(err); {
	case pb.Code == "RATE_LIMITED":
		return writeRateLimited
	case pb.Code == "QUOTA_EXCEEDED":
		return writeQuota
	case pb.Status < http.StatusInternalServerError:
		return writeRejected
	}
	return writeFailed
}

// writeHandler is a handler that writes one record and says whether the scan flagged it: under an Idempotency-Key the body it returns is
// no longer the record but its bytes.
type writeHandler func(r *http.Request, p authorization.Principal, flagged *bool) (int, any, error)

// writeRoute is role for the routes that write memory: each request is counted once, by how it was answered (D99), whichever step
// answered it. Not counted: a replay (the request it repeats was) and a caller who left. A request without a valid token does not get here.
func (a *API) writeRoute(h writeHandler, roles ...string) http.HandlerFunc {
	return a.respond(func(r *http.Request, p authorization.Principal) (status int, body any, err error) {
		flagged, panicked := false, true
		defer func() {
			answer, _ := body.(*withHeaders)
			switch {
			case panicked:
				a.countWrite(writeFailed)
			case callerLeft(r, err), answer != nil && answer.replayed:
			default:
				a.countWrite(outcomeOf(err, flagged))
			}
		}()
		if err = permit(p, roles...); err == nil {
			status, body, err = h(r, p, &flagged)
		}
		panicked = false
		return status, body, err
	})
}
