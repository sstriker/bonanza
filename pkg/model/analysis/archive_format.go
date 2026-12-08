package analysis

import (
	"strings"

	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"
)

func inferArchiveFormatFromURL(url string) (model_analysis_pb.HttpArchiveContents_Key_Format, bool) {
	// File extensions recognized by Bazel, in the order in which
	// they are matched.
	for _, format := range []struct {
		suffixes []string
		format   model_analysis_pb.HttpArchiveContents_Key_Format
	}{
		{[]string{".zip", ".jar", ".war", ".aar", ".nupkg", ".whl"}, model_analysis_pb.HttpArchiveContents_Key_ZIP},
		{[]string{".tar"}, model_analysis_pb.HttpArchiveContents_Key_TAR},
		{[]string{".tar.gz", ".tgz"}, model_analysis_pb.HttpArchiveContents_Key_TAR_GZ},
		{[]string{".tar.xz", ".txz"}, model_analysis_pb.HttpArchiveContents_Key_TAR_XZ},
		{[]string{".tar.zst", ".tzst"}, model_analysis_pb.HttpArchiveContents_Key_TAR_ZST},
		{[]string{".tar.bz2", ".tbz"}, model_analysis_pb.HttpArchiveContents_Key_TAR_BZ2},
	} {
		for _, suffix := range format.suffixes {
			if strings.HasSuffix(url, suffix) {
				return format.format, true
			}
		}
	}
	return 0, false
}
