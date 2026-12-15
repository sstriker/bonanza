package tag_test

import (
	"context"
	"crypto/sha256"
	"testing"

	model_tag "bonanza.build/pkg/model/tag"

	"github.com/stretchr/testify/require"
)

// recordingBoundUpdater records calls in a shared log, and retains the
// receivers of result tags, so that tests can deliver outcomes.
type recordingBoundUpdater struct {
	log       *[]string
	receivers []model_tag.ResultTagOutcomeReceiver[int]
}

func (u *recordingBoundUpdater) UpdateTag(ctx context.Context, keyHash [sha256.Size]byte, reference int) error {
	*u.log = append(*u.log, "UpdateTag")
	return nil
}

func (u *recordingBoundUpdater) UpdateResultTag(ctx context.Context, keyHash [sha256.Size]byte, reference int, mode model_tag.ResultTagMode, receiver model_tag.ResultTagOutcomeReceiver[int]) error {
	*u.log = append(*u.log, "UpdateResultTag")
	u.receivers = append(u.receivers, receiver)
	return nil
}

type recordingReceiver struct {
	log      *[]string
	outcomes []model_tag.ResultTagOutcome[int]
}

func (r *recordingReceiver) ReceiveResultTagOutcome(outcome model_tag.ResultTagOutcome[int]) {
	*r.log = append(*r.log, "ReceiveResultTagOutcome")
	r.outcomes = append(r.outcomes, outcome)
}

func TestForgettingBoundUpdater(t *testing.T) {
	ctx := context.Background()
	keyHash := [sha256.Size]byte{1, 2, 3}

	newUpdater := func() (*[]string, *recordingBoundUpdater, model_tag.BoundUpdater[int]) {
		var log []string
		base := &recordingBoundUpdater{log: &log}
		return &log, base, model_tag.NewForgettingBoundUpdater[int](base, func(forgottenKeyHash [sha256.Size]byte) {
			require.Equal(t, keyHash, forgottenKeyHash)
			log = append(log, "forget")
		})
	}

	t.Run("UpdateTag", func(t *testing.T) {
		// The tag is forgotten before it is written.
		log, _, updater := newUpdater()
		require.NoError(t, updater.UpdateTag(ctx, keyHash, 42))
		require.Equal(t, []string{"forget", "UpdateTag"}, *log)
	})

	t.Run("UpdateResultTag", func(t *testing.T) {
		// The tag is forgotten before it is written, and once
		// more when storage reports the value it kept, before
		// the outcome is forwarded.
		log, base, updater := newUpdater()
		receiver := &recordingReceiver{log: log}
		require.NoError(t, updater.UpdateResultTag(ctx, keyHash, 42, model_tag.ResultTagModeResult, receiver))
		require.Equal(t, []string{"forget", "UpdateResultTag"}, *log)

		require.Len(t, base.receivers, 1)
		outcome := model_tag.ResultTagOutcome[int]{Kept: 7, Complete: true, Reported: true}
		base.receivers[0].ReceiveResultTagOutcome(outcome)
		require.Equal(t, []string{"forget", "UpdateResultTag", "forget", "ReceiveResultTagOutcome"}, *log)
		require.Equal(t, []model_tag.ResultTagOutcome[int]{outcome}, receiver.outcomes)
	})
}
