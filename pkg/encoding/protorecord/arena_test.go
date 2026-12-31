package protorecord_test

import (
	"strings"
	"testing"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	testlinks_pb "bonanza.build/pkg/proto/encoding/protorecord/testlinks"
	testmessages_pb "bonanza.build/pkg/proto/encoding/protorecord/testmessages"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"
)

func TestArena(t *testing.T) {
	t.Run("ReusedBuilder", func(t *testing.T) {
		// Payloads that are stored in an arena should not be
		// affected by the builder being reused, nor by other
		// payloads being added. Use sizes that cause payloads
		// to be spread out across many blocks.
		var arena protorecord.Arena
		var builder testmessages_pb.NestedBuilder
		var expected, actual []protorecord.Built[testmessages_pb.NestedView]
		for i := range 2000 {
			text := strings.Repeat("x", i%1000)
			builder = testmessages_pb.NestedBuilder{}
			payload, ok := arena.Marshal(builder.SetText(text).Build())
			require.True(t, ok)
			actual = append(actual, payload)
			expected = append(expected, (&testmessages_pb.NestedBuilder{}).SetText(text).Build())
		}
		for i := range expected {
			require.Equal(t, expected[i].SizeBytes(), actual[i].SizeBytes())
			require.Equal(t, util.Must(protorecord.Marshal(expected[i])), util.Must(protorecord.Marshal(actual[i])))
		}

		// It should also be possible to store the payloads in
		// other messages.
		require.Equal(
			t,
			util.Must(protorecord.Marshal((&testmessages_pb.NestedBuilder{}).SetChildren(protorecord.BuildRepeatedMessage(expected...)).Build())),
			util.Must(protorecord.Marshal((&testmessages_pb.NestedBuilder{}).SetChildren(protorecord.BuildRepeatedMessage(actual...)).Build())),
		)
	})

	t.Run("EmptyMessage", func(t *testing.T) {
		// Messages that are empty should remain set.
		var arena protorecord.Arena
		payload, ok := arena.Marshal((&testmessages_pb.NestedBuilder{}).Build())
		require.True(t, ok)
		require.True(t, payload.IsSet())
		require.Empty(t, util.Must(protorecord.Marshal(payload)))
	})

	t.Run("Unset", func(t *testing.T) {
		var arena protorecord.Arena
		_, ok := arena.Marshal(protorecord.Built[testmessages_pb.NestedView]{})
		require.False(t, ok)
	})

	t.Run("List", func(t *testing.T) {
		// Payloads that are not messages have a different field
		// layout, which should be preserved.
		var arena protorecord.Arena
		list := protorecord.BuildRepeatedInt[int32](1, 2, 3)
		payload, ok := arena.Marshal(list)
		require.True(t, ok)
		require.Equal(
			t,
			util.Must(protorecord.Marshal((&testmessages_pb.RepeatedScalarsBuilder{}).SetInt32(list).Build())),
			util.Must(protorecord.Marshal((&testmessages_pb.RepeatedScalarsBuilder{}).SetInt32(payload).Build())),
		)
	})

	t.Run("UnknownFields", func(t *testing.T) {
		// Messages containing unknown fields can't be converted
		// to keys. Storing them in an arena should not hide the
		// presence of these fields.
		text := strings.Repeat("x", 10)
		view := util.Must(protorecord.Parse[wellknown.EmptyView](
			util.Must(protorecord.Marshal(wellknown.NewStringValue(text))),
			0,
		))
		var arena protorecord.Arena
		message := protorecord.NewEmbedded(view, func(int) *int { panic("message does not contain links") })
		payload, ok := arena.Marshal(message)
		require.True(t, ok)
		require.NotZero(t, payload.Flags())
		require.Equal(t, message.Flags(), payload.Flags())
	})

	t.Run("Links", func(t *testing.T) {
		// The indices of links may not have been assigned yet.
		var arena protorecord.Arena
		index := testlinks_pb.Link(-1)
		_, ok := arena.Marshal((&testlinks_pb.LinksBuilder{}).SetLink(&index).Build())
		require.False(t, ok)
	})

	t.Run("TooLarge", func(t *testing.T) {
		var arena protorecord.Arena
		_, ok := arena.Marshal(wellknown.NewStringValue(strings.Repeat("x", 2000)))
		require.False(t, ok)
	})

	t.Run("Concurrency", func(t *testing.T) {
		// Payloads may be marshaled while others are being
		// added to the same block. This test is only effective
		// if the race detector is enabled.
		var arena protorecord.Arena
		payloads := make(chan protorecord.Built[wellknown.StringValueView], 1)
		done := make(chan []string)
		go func() {
			var values []string
			var last protorecord.Built[wellknown.StringValueView]
			for payload := range payloads {
				values = append(values, protorecord.ToView(payload).GetValue())
				if last.IsSet() {
					protorecord.ToView(last)
				}
				last = payload
			}
			done <- values
		}()
		var expected []string
		for i := range 5000 {
			value := strings.Repeat(string(rune('a'+i%26)), 1+i%40)
			expected = append(expected, value)
			payload, ok := arena.Marshal(wellknown.NewStringValue(value))
			require.True(t, ok)
			payloads <- payload
		}
		close(payloads)
		require.Equal(t, expected, <-done)
	})

	t.Run("Allocations", func(t *testing.T) {
		// Only blocks should be allocated.
		var arena protorecord.Arena
		builder := &wellknown.StringValueBuilder{}
		require.Equal(t, 0.0, testing.AllocsPerRun(1000, func() {
			*builder = wellknown.StringValueBuilder{}
			if _, ok := arena.Marshal(builder.SetValue("Hello").Build()); !ok {
				panic("payload is not stored")
			}
		}))
	})
}
