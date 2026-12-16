package evaluation

import (
	"sync"

	model_core "bonanza.build/pkg/model/core"
	model_core_pb "bonanza.build/pkg/proto/model/core"

	"github.com/prometheus/client_golang/prometheus"
)

// PROTOTYPE: one cut key per external repo (perf-int §18f).
//
// The cuts of deep entries stop at the keys of the source tier. For
// source trees, that is one key per directory: an edit build evaluates
// the key of every directory in the cuts of the units that it looks
// up, even in repos that never change. The value of a directory in a
// fetched repo is a function of the value of its parent directory
// (and of keys that every directory depends on), and thus eventually
// of the value of the root directory of the repo, which identifies its
// contents.
//
// RepoCut lets the walk of a cut pass through such keys, as if they
// were not part of the stop set. The walk then continues to the parent
// directory, and stops at the root directory of the repo, which does
// not pass. An unchanged repo is then validated by looking up a single
// key, and a repo whose contents change yields a different value of
// its root directory, which causes every deep entry whose cut contains
// it to miss.
//
// Keys of local repos, whose contents are provided by the client and
// change with every edit, are not passed through. They keep one key
// per directory, so that an edit only invalidates the deep entries of
// the directories that changed. Which repos are local is derived from
// the value of a key that is overridden by the client.
//
// Whether a key passes through is decided when its KeyState is
// created, and does not depend on how its value is obtained, so that
// cuts don't depend on which deep entries yielded hits.
type RepoCut interface {
	// GetName returns a string identifying the rules by which keys
	// are classified. It is part of the hashes of stop sets, so
	// that builders using different rules don't use each other's
	// lists of keys in cuts.
	GetName() string
	// GetSpecificationKey returns the key whose overridden value is
	// passed to NewClassifier().
	GetSpecificationKey() model_core_pb.TopLevelAnyView
	// NewClassifier returns a function that decides which keys the
	// walk of a cut passes through, given the overridden value of
	// the specification key.
	NewClassifier(specification []byte, degree int) (RepoCutClassifier, error)
}

// RepoCutClassifier returns whether the walk of a cut may pass through
// a key, meaning that its value is a function of the values of its
// dependencies that are of the same repo, and that the repo is not
// local.
type RepoCutClassifier func(keyTypeName string, key model_core_pb.TopLevelAnyView, degree int) bool

var (
	repoCutPrometheusMetrics sync.Once

	repoCutKeysTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Namespace: "bonanza",
			Subsystem: "evaluation",
			Name:      "repo_cut_keys_total",
			Help:      "Number of keys of the source tier created, by whether the walk of a cut passes through them.",
		},
		[]string{"outcome"},
	)
)

func registerRepoCutMetrics() {
	repoCutPrometheusMetrics.Do(func() {
		prometheus.MustRegister(repoCutKeysTotal)
	})
}

// repoCutState is the state of a RecursiveComputer that pertains to
// RepoCut. It is protected by the RecursiveComputer's lock.
type repoCutState struct {
	initialized bool
	classifier  RepoCutClassifier
}

// isRepoCutPassThroughLocked returns whether the walk of a cut may
// pass through a key that is being created. This method must be
// called with the RecursiveComputer's lock held.
func (rc *RecursiveComputer[TReference, TMetadata]) isRepoCutPassThroughLocked(keyMessageFetcher messageFetcher[TReference, TMetadata], keyTypeName string, tier int8) bool {
	f := rc.frontier
	if f == nil || f.repoCut == nil || tier < 0 || len(f.tierStopSets[tier]) > 0 {
		// Only keys of tiers without deep entries are
		// passed through, as these are never units.
		return false
	}
	s := &rc.repoCut
	if !s.initialized {
		s.initialized = true
		s.classifier = rc.newRepoCutClassifierLocked()
	}
	if s.classifier == nil {
		return false
	}
	fetcher, ok := keyMessageFetcher.(*staticMessageFetcher[TReference, TMetadata])
	if !ok {
		return false
	}
	key := fetcher.message
	passThrough := s.classifier(keyTypeName, key.Message, key.OutgoingReferences.GetDegree())
	if passThrough {
		repoCutKeysTotal.WithLabelValues("PassThrough").Inc()
	} else {
		repoCutKeysTotal.WithLabelValues("Stop").Inc()
	}
	return passThrough
}

// newRepoCutClassifierLocked creates the classifier of RepoCut from
// the overridden value of its specification key. Nil is returned if
// the specification key is not overridden, meaning that no keys are
// passed through.
func (rc *RecursiveComputer[TReference, TMetadata]) newRepoCutClassifierLocked() RepoCutClassifier {
	repoCut := rc.frontier.repoCut
	specificationKeyReference, err := model_core.ComputeTopLevelMessageReference(
		model_core.NewSimpleTopLevelMessage[TReference](repoCut.GetSpecificationKey()),
		rc.referenceFormat,
	)
	if err != nil {
		return nil
	}
	ks, ok := rc.keys[specificationKeyReference]
	if !ok {
		return nil
	}
	vs, ok := ks.valueState.(*overriddenValueState[TReference, TMetadata])
	if !ok {
		return nil
	}
	classifier, err := repoCut.NewClassifier(vs.value.Message, vs.value.OutgoingReferences.GetDegree())
	if err != nil {
		return nil
	}
	return classifier
}
