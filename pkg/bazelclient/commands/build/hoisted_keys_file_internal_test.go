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

func TestFormatHoistedKeysFile(t *testing.T) {
	require.Equal(
		t,
		hoistedKeysFileHeader,
		formatHoistedKeysFile(hoistedKeysFile{hoistedKeys: model_evaluation.NewHoistedKeys(nil)}),
	)
	require.Equal(
		t,
		hoistedKeysFileHeader+`ERASED_KEY 0000000000000123
ERASED_KEY fedcba9876543210
KEY_TYPE 0000000000000007
footprint-source-keys 128
`,
		formatHoistedKeysFile(hoistedKeysFile{
			hoistedKeys: model_evaluation.NewHoistedKeys(map[model_evaluation_pb.KeyReferenceType][]uint64{
				model_evaluation_pb.KeyReferenceType_KEY_TYPE:   {7},
				model_evaluation_pb.KeyReferenceType_ERASED_KEY: {0xfedcba9876543210, 0x123},
			}),
			maximumFootprintSourceKeys: 128,
		}),
	)
}

func TestParseHoistedKeysFile(t *testing.T) {
	t.Run("Success", func(t *testing.T) {
		file, err := parseHoistedKeysFile(strings.NewReader("# Comment\n\nKEY_TYPE 0000000000000007\nERASED_KEY fedcba9876543210\r\nERASED_KEY 0000000000000001\nERASED_KEY 0000000000000001"))
		require.NoError(t, err)
		require.Equal(t, model_evaluation.NewHoistedKeys(map[model_evaluation_pb.KeyReferenceType][]uint64{
			model_evaluation_pb.KeyReferenceType_ERASED_KEY: {1, 0xfedcba9876543210},
			model_evaluation_pb.KeyReferenceType_KEY_TYPE:   {7},
		}), file.hoistedKeys)
		// Without the line, builds don't use footprints.
		require.Zero(t, file.maximumFootprintSourceKeys)

		// Formatting and parsing should be symmetric.
		actual, err := parseHoistedKeysFile(strings.NewReader(formatHoistedKeysFile(file)))
		require.NoError(t, err)
		require.Equal(t, file, actual)
	})

	t.Run("FootprintSourceKeys", func(t *testing.T) {
		file := hoistedKeysFile{
			hoistedKeys:                model_evaluation.NewHoistedKeys(nil),
			maximumFootprintSourceKeys: 128,
		}
		actual, err := parseHoistedKeysFile(strings.NewReader(formatHoistedKeysFile(file)))
		require.NoError(t, err)
		require.Equal(t, file, actual)
	})

	for name, testCase := range map[string]struct {
		line    string
		message string
	}{
		"MissingType":           {"0000000000000001", "line 2 does not consist of a key reference type and a key reference"},
		"TooManyFields":         {"KEY 0000000000000001 KEY", "line 2 does not consist of a key reference type and a key reference"},
		"UnknownType":           {"FOO 0000000000000001", "line 2 has unknown key reference type \"FOO\""},
		"ReferenceTooShort":     {"KEY 1", "line 2 has a key reference that does not consist of 16 hexadecimal digits"},
		"ReferenceTooLong":      {"KEY 00000000000000001", "line 2 has a key reference that does not consist of 16 hexadecimal digits"},
		"ReferenceSign":         {"KEY +000000000000001", "line 2 has a key reference that does not consist of 16 hexadecimal digits"},
		"ReferenceHexadecimal":  {"KEY 000000000000000g", "line 2 has a key reference that does not consist of 16 hexadecimal digits"},
		"FootprintSourceKeys":   {"footprint-source-keys 0x80", "line 2 has a maximum number of source keys of footprints that is not a positive integer"},
		"NoFootprintSourceKeys": {"footprint-source-keys 0", "line 2 has a maximum number of source keys of footprints that is not a positive integer"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseHoistedKeysFile(strings.NewReader("KEY 0000000000000001\n" + testCase.line + "\n"))
			require.EqualError(t, err, testCase.message)
		})
	}
}

func TestReadHoistedKeysFile(t *testing.T) {
	// Builds of workspaces for which no set has been trained use an
	// empty set, causing only keys that are overridden to be
	// hoisted, in addition to keys whose graphlets are tall.
	t.Run("NoPath", func(t *testing.T) {
		file, err := readHoistedKeysFile("")
		require.NoError(t, err)
		require.Equal(t, hoistedKeysFile{hoistedKeys: model_evaluation.NewHoistedKeys(nil)}, file)
	})

	t.Run("Nonexistent", func(t *testing.T) {
		file, err := readHoistedKeysFile(filepath.Join(t.TempDir(), "hoisted_keys"))
		require.NoError(t, err)
		require.Equal(t, hoistedKeysFile{hoistedKeys: model_evaluation.NewHoistedKeys(nil)}, file)
	})

	t.Run("EmptyFile", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "hoisted_keys")
		require.NoError(t, os.WriteFile(p, nil, 0o666))
		file, err := readHoistedKeysFile(p)
		require.NoError(t, err)
		require.Equal(t, hoistedKeysFile{hoistedKeys: model_evaluation.NewHoistedKeys(nil)}, file)
	})
}
