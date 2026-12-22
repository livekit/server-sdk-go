package main

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/livekit/protocol/livekit"
	lksdk "github.com/livekit/server-sdk-go/v2"
	"github.com/livekit/server-sdk-go/v2/datatrack"
	"github.com/stretchr/testify/require"
)

func TestRejoinKeepsOneReaderPerDataTrack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan *datatrack.RemoteTrack, 3)
		onPublish := subscribeOnce(t.Context(), func(_ context.Context, track *datatrack.RemoteTrack) {
			started <- track
			<-track.Unpublished()
		})
		room := lksdk.NewRoom(&lksdk.RoomCallback{
			ParticipantCallback: lksdk.ParticipantCallback{OnDataTrackPublished: onPublish},
		})
		defer room.Disconnect()
		join := func(sid, trackSID string, handle uint32) {
			room.OnParticipantUpdate([]*livekit.ParticipantInfo{{
				Sid: sid, Identity: "publisher", State: livekit.ParticipantInfo_ACTIVE,
				DataTracks: []*livekit.DataTrackInfo{{Sid: trackSID, PubHandle: handle, Name: "data"}},
			}})
			synctest.Wait()
		}
		join("PA", "DTR_1", 1)
		require.Len(t, started, 1)
		reader := <-started
		join("PB", "DTR_2", 1)
		require.Equal(t, livekit.TrackID("DTR_2"), reader.Info().SID)
		require.Empty(t, started)
		join("PC", "DTR_3", 2)
		require.Len(t, started, 1)
		require.NotSame(t, reader, <-started)
	})
}
