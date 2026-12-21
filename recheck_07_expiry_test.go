package lksdk

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// Recheck of sdk/07-v2's one-minute replacedSIDs expiry, with server-set join times: a rejoin whose
// old DISCONNECTED was missed, then a late stale ACTIVE and a late DISCONNECTED from the old SID
// two minutes on. The current participant must stay.
func TestRecheckReplacedSIDExpiryWithJoinTimes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &eventRoom{Room: NewRoom(nil)}
		defer r.engine.Close()
		r.update(active("PA", 1000))
		r.update(active("PB", 2000))
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		r.update(active("PA", 1000))
		require.Equal(t, "PB", r.GetParticipantByIdentity("dev-1").SID())
		r.update(gone("PA"))
		require.Equal(t, "PB", r.GetParticipantByIdentity("dev-1").SID())
	})
}
