package lib

import (
	"strconv"
	"testing"
	"time"
)

func snowflakeAt(at time.Time) string {
	return strconv.FormatUint(uint64(at.UnixMilli()-EpochDiscord)<<22, 10)
}

// Deletes of old, fresh and other messages keep their three queues once the
// route's bucket is learned, whichever of them Discord answered.
func TestLearnedBucketKeepsMessageDeletesApart(t *testing.T) {
	const messages = "/api/v10/channels/203039963636301824/messages/"
	old := messages + snowflakeAt(time.Now().Add(-30*24*time.Hour))
	fresh := messages + snowflakeAt(time.Now())
	ordinary := messages + snowflakeAt(time.Now().Add(-time.Hour))

	answeredWith("DELETE", ordinary, "test-delete-ordinary")
	before := routeOf("DELETE", ordinary, "")
	answeredWith("DELETE", old, "test-delete-old")
	answeredWith("DELETE", fresh, "test-delete-fresh")

	if got := routeOf("DELETE", ordinary, ""); got != before {
		t.Errorf("the ordinary queue moved from %q to %q on another rule's answer", before, got)
	}
	queues := map[string]bool{routeOf("DELETE", old, ""): true, routeOf("DELETE", fresh, ""): true, before: true}
	if len(queues) != 3 {
		t.Errorf("deletes share queues: %v", queues)
	}
}
