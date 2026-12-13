package pbx

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/devopshaven/gobelisk/pkg/config"
	"github.com/devopshaven/gobelisk/pkg/dialplan"
	"github.com/devopshaven/gobelisk/pkg/ivr"
)

func TestTimeConditionRoutesByClock(t *testing.T) {
	cfg := config.Default()

	dp := dialplan.New()
	if err := dialplan.ApplyConfig(dp, ivr.NewManager(), `
timegroup office mon-fri 09:00-17:00
timecondition hours group office -> 101 else 102
`); err != nil {
		t.Fatalf("ApplyConfig: %v", err)
	}
	var clock atomic.Int64
	clock.Store(time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC).UnixNano()) // Wednesday
	dp.Now = func() time.Time { return time.Unix(0, clock.Load()).UTC() }

	server := startServer(t, cfg, dp)

	ua101 := newTestUA(t)
	ua102 := newTestUA(t)
	ua101.register("101", server)
	ua102.register("102", server)
	caller := newTestUA(t)

	// Inside office hours the condition routes to 101.
	caller.send(invite("tc-inside", "100", "hours", caller.addr, server), server)
	caller.expect("100 Trying", 2*time.Second)
	inv := ua101.expect("INVITE", 2*time.Second)
	ua102.expectNone(300 * time.Millisecond)
	ua101.send(respond(inv, 486, "Busy Here", "101", ua101), server)
	caller.expect("486", 2*time.Second)

	// Outside office hours (weekend) the same dial string routes to 102.
	clock.Store(time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC).UnixNano()) // Saturday
	caller.send(invite("tc-outside", "100", "hours", caller.addr, server), server)
	caller.expect("100 Trying", 2*time.Second)
	inv = ua102.expect("INVITE", 2*time.Second)
	ua101.expectNone(300 * time.Millisecond)
	ua102.send(respond(inv, 486, "Busy Here", "102", ua102), server)
	caller.expect("486", 2*time.Second)
}
