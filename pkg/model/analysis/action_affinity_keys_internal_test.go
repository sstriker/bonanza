package analysis

import (
	"testing"

	"bonanza.build/pkg/storage/object"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"
	"github.com/stretchr/testify/require"
)

func TestActionAffinityKeys(t *testing.T) {
	repoA := []path.Component{
		path.MustNewComponent("external"),
		path.MustNewComponent("repo_a+"),
	}
	repoB := []path.Component{
		path.MustNewComponent("external"),
		path.MustNewComponent("repo_b+"),
	}
	moduleExtension := []path.Component{
		path.MustNewComponent("modextwd"),
		path.MustNewComponent("repo_a+"),
	}

	t.Run("NewForWorkingDirectory", func(t *testing.T) {
		keys := newActionAffinityKeys()

		// All commands executed by the same repository rule or
		// module extension should share the same affinity key.
		keyA := keys.newForWorkingDirectory(repoA)
		require.Len(t, keyA, 32)
		require.Equal(t, keyA, keys.newForWorkingDirectory(repoA))

		// Different repository rules or module extensions
		// should use different affinity keys.
		require.NotEqual(t, keyA, keys.newForWorkingDirectory(repoB))
		require.NotEqual(t, keyA, keys.newForWorkingDirectory(moduleExtension))

		// Affinity keys are specific to a single build, and
		// thus differ between computers.
		require.NotEqual(t, keyA, newActionAffinityKeys().newForWorkingDirectory(repoA))
	})

	t.Run("RegisterAndUnregister", func(t *testing.T) {
		keys := newActionAffinityKeys()
		action1 := object.MustNewSHA256V1LocalReference("6b4d3e6d6e5e7bd1e8f2c04ab6e48fdde4e8f5a6b6b5d1c3c2a0d38d5e0c3b8a", 100, 0, 0, 0)
		action2 := object.MustNewSHA256V1LocalReference("1b06a1f1a4f8de0a6b3c1cd2f0a27e5c5c39c6c9e6f6b3c7b0e1c8e2bd2a0b9f", 200, 0, 0, 0)
		affinityKey := keys.newForWorkingDirectory(repoA)

		// Without registration, no affinity key is returned.
		require.Nil(t, keys.get(action1))

		keys.register(action1, affinityKey)
		require.Equal(t, affinityKey, keys.get(action1))
		require.Nil(t, keys.get(action2))

		keys.unregister(action1)
		require.Nil(t, keys.get(action1))

		// Registering an empty affinity key is a no-op.
		keys.register(action2, nil)
		require.Nil(t, keys.get(action2))
	})
}
