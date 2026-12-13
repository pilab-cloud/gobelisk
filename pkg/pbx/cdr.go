package pbx

import (
	"time"

	"github.com/devopshaven/gobelisk/pkg/cdr"
)

// callSummary builds the CDR record snapshot for a finished call.
func callSummary(c *Call) cdr.Record {
	end := time.Now()
	start := c.StartTime
	if start.IsZero() {
		start = end
	}

	status := cdr.StatusNoAnswer
	switch {
	case c.Answered:
		status = cdr.StatusAnswered
	case c.wasCanceled():
		status = cdr.StatusCanceled
	}

	direction := cdr.DirectionInternal
	switch {
	case c.Inbound:
		direction = cdr.DirectionInbound
	case c.Trunk != "" || c.Peer != "":
		direction = cdr.DirectionOutbound
	}

	rec := cdr.Record{
		CallID:    c.CallID,
		From:      userFromURI(c.From),
		To:        c.To,
		Direction: direction,
		Status:    status,
		Trunk:     c.Trunk,
		Extension: c.CalleeExt,

		StartTime: start,
		EndTime:   end,
		Duration:  end.Sub(start),
	}
	if !c.AnswerTime.IsZero() && !c.AnswerTime.Before(start) {
		rec.AnswerTime = c.AnswerTime
		rec.RingDuration = c.AnswerTime.Sub(start)
		rec.BillableDuration = end.Sub(c.AnswerTime)
	}
	meta := map[string]string{}
	if c.MeetingID != "" {
		meta["meeting_id"] = c.MeetingID
		meta["meeting_session_id"] = c.SessionID
	}
	if c.Queue != "" {
		meta["queue"] = c.Queue
	}
	if len(meta) > 0 {
		rec.Metadata = meta
	}
	return rec
}

// exportCDR writes one record for a finished call (GOBELISK-49). Status is
// derived from how the call ended: answered, cancelled before answer, or
// never answered. Ring and billable durations are only set when there was an
// answer.
func (s *Server) exportCDR(c *Call) {
	if c == nil {
		return
	}
	rec := callSummary(c)
	s.exportCDRRecord(c.CallID, rec)
}

func (s *Server) exportCDRRecord(callID string, rec cdr.Record) {
	s.cdrMu.Lock()
	defer s.cdrMu.Unlock()
	if s.cdrExporter == nil || s.cdrClosed {
		// The server is shutting down; a late record is dropped rather than
		// racing the exporter close.
		return
	}
	if err := s.cdrExporter.Export(rec); err != nil {
		s.log.Warn().Err(err).Str("callID", callID).Msg("cannot export CDR")
	}
}
