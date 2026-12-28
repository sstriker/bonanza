package query

import (
	"testing"

	"bonanza.build/pkg/bazelclient/arguments"
	"bonanza.build/pkg/label"
	model_analysis_pb "bonanza.build/pkg/proto/model/analysis"

	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/stretchr/testify/require"
)

func TestGetQueryResultOrder(t *testing.T) {
	newQuery := func(s string) label.Query[label.ApparentTargetPattern] {
		return util.Must(label.NewQuery(s, label.NewApparentTargetPattern))
	}

	t.Run("Auto", func(t *testing.T) {
		// Like Bazel, only somepath() is printed in dependency
		// order by default, so that the path is printed from
		// start to end.
		require.Equal(t, model_analysis_pb.QueryResult_LABEL, getQueryResultOrder(arguments.OrderOutput_Auto, newQuery("deps(@foo//:a)")))
		require.Equal(t, model_analysis_pb.QueryResult_DEPENDENCIES, getQueryResultOrder(arguments.OrderOutput_Auto, newQuery("somepath(@foo//:a, @foo//:b)")))
		require.Equal(t, model_analysis_pb.QueryResult_LABEL, getQueryResultOrder(arguments.OrderOutput_Auto, newQuery("somepath(@foo//:a, @foo//:b) + @foo//:c")))
	})

	t.Run("Explicit", func(t *testing.T) {
		require.Equal(t, model_analysis_pb.QueryResult_LABEL, getQueryResultOrder(arguments.OrderOutput_No, newQuery("somepath(@foo//:a, @foo//:b)")))
		require.Equal(t, model_analysis_pb.QueryResult_DEPENDENCIES, getQueryResultOrder(arguments.OrderOutput_Deps, newQuery("deps(@foo//:a)")))
		require.Equal(t, model_analysis_pb.QueryResult_DEPENDENCIES, getQueryResultOrder(arguments.OrderOutput_Full, newQuery("deps(@foo//:a)")))
	})
}
