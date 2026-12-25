package build

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	model_evaluation "bonanza.build/pkg/model/evaluation"
	model_evaluation_pb "bonanza.build/pkg/proto/model/evaluation"

	"github.com/stretchr/testify/require"
)

func TestFormatHoistedKeys(t *testing.T) {
	require.Equal(
		t,
		hoistedKeysFileHeader,
		formatHoistedKeys(model_evaluation.NewHoistedKeys(nil)),
	)
	require.Equal(
		t,
		hoistedKeysFileHeader+`ERASED_KEY 0000000000000123
ERASED_KEY fedcba9876543210
KEY_TYPE 0000000000000007
`,
		formatHoistedKeys(model_evaluation.NewHoistedKeys(map[model_evaluation_pb.KeyReferenceType][]uint64{
			model_evaluation_pb.KeyReferenceType_KEY_TYPE:   {7},
			model_evaluation_pb.KeyReferenceType_ERASED_KEY: {0xfedcba9876543210, 0x123},
		})),
	)
}

func TestParseHoistedKeys(t *testing.T) {
	t.Run("Success", func(t *testing.T) {
		hoistedKeys, err := parseHoistedKeys(strings.NewReader("# Comment\n\nKEY_TYPE 0000000000000007\nERASED_KEY fedcba9876543210\r\nERASED_KEY 0000000000000001\nERASED_KEY 0000000000000001"))
		require.NoError(t, err)
		require.Equal(t, model_evaluation.NewHoistedKeys(map[model_evaluation_pb.KeyReferenceType][]uint64{
			model_evaluation_pb.KeyReferenceType_ERASED_KEY: {1, 0xfedcba9876543210},
			model_evaluation_pb.KeyReferenceType_KEY_TYPE:   {7},
		}), hoistedKeys)

		// Formatting and parsing should be symmetric.
		actual, err := parseHoistedKeys(strings.NewReader(formatHoistedKeys(hoistedKeys)))
		require.NoError(t, err)
		require.Equal(t, hoistedKeys, actual)
	})

	for name, testCase := range map[string]struct {
		line    string
		message string
	}{
		"MissingType":          {"0000000000000001", "line 2 does not consist of a key reference type and a key reference"},
		"TooManyFields":        {"KEY 0000000000000001 KEY", "line 2 does not consist of a key reference type and a key reference"},
		"UnknownType":          {"FOO 0000000000000001", "line 2 has unknown key reference type \"FOO\""},
		"ReferenceTooShort":    {"KEY 1", "line 2 has a key reference that does not consist of 16 hexadecimal digits"},
		"ReferenceTooLong":     {"KEY 00000000000000001", "line 2 has a key reference that does not consist of 16 hexadecimal digits"},
		"ReferenceSign":        {"KEY +000000000000001", "line 2 has a key reference that does not consist of 16 hexadecimal digits"},
		"ReferenceHexadecimal": {"KEY 000000000000000g", "line 2 has a key reference that does not consist of 16 hexadecimal digits"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseHoistedKeys(strings.NewReader("KEY 0000000000000001\n" + testCase.line + "\n"))
			require.EqualError(t, err, testCase.message)
		})
	}
}

func TestReadHoistedKeysFile(t *testing.T) {
	// Builds of workspaces for which no set has been trained use an
	// empty set, causing only keys that are overridden to be
	// hoisted, in addition to keys whose graphlets are tall.
	t.Run("NoPath", func(t *testing.T) {
		hoistedKeys, err := readHoistedKeysFile("")
		require.NoError(t, err)
		require.True(t, hoistedKeys.IsEmpty())
	})

	t.Run("Nonexistent", func(t *testing.T) {
		hoistedKeys, err := readHoistedKeysFile(filepath.Join(t.TempDir(), "hoisted_keys"))
		require.NoError(t, err)
		require.True(t, hoistedKeys.IsEmpty())
	})

	t.Run("EmptyFile", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "hoisted_keys")
		require.NoError(t, os.WriteFile(p, nil, 0o666))
		hoistedKeys, err := readHoistedKeysFile(p)
		require.NoError(t, err)
		require.True(t, hoistedKeys.IsEmpty())
	})
}
