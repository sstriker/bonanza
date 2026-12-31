package render

import (
	"strings"
	"time"

	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	messagetype_pb "bonanza.build/pkg/proto/encoding/protorecord/messagetype"
	model_command_pb "bonanza.build/pkg/proto/model/command"
	model_core_btree_pb "bonanza.build/pkg/proto/model/core/btree"
	"bonanza.build/pkg/storage/object"
)

var (
	argumentNodeFullName                  = messagetype_pb.Name((model_command_pb.Command_ArgumentNodeView{}).Type())
	argumentNodeParentFullName            = messagetype_pb.Name((model_command_pb.Command_ArgumentNode_ParentView{}).Type())
	environmentVariableListFullName       = messagetype_pb.Name((model_command_pb.EnvironmentVariableListView{}).Type())
	environmentVariableListParentFullName = messagetype_pb.Name((model_command_pb.EnvironmentVariableList_ParentView{}).Type())
	executionTimingsFullName              = messagetype_pb.Name((model_command_pb.ExecutionTimingsView{}).Type())
)

// isShellSafe returns true if a string can be used as a word in a
// POSIX shell without any quoting.
func isShellSafe(s string) bool {
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("%+,-./:=@_", c)) {
			return false
		}
	}
	return true
}

// renderStringTemplate renders a StringTemplate as a word in POSIX
// shell syntax. Directives are rendered as variable expansions (e.g.,
// "--foo=${input_root_absolute_path}/bar"). Strings without directives
// are only quoted if needed, using single quotes. Strings containing
// directives are always placed in double quotes, so that the directives
// remain visible as variables, while preventing the shell from
// splitting their expansions into multiple fields.
func renderStringTemplate(template model_command_pb.StringTemplateView) Doc {
	parts := template.GetParts()
	prefix := template.GetPrefix()
	if parts.Len() == 0 {
		if prefix != "" && isShellSafe(prefix) {
			return Styled(RoleLiteral, prefix)
		}
		return Styled(RoleLiteral, "'"+strings.ReplaceAll(prefix, "'", `'\''`)+"'")
	}

	docs := []Doc{Styled(RoleLiteral, `"`+doubleQuoteEscaper.Replace(prefix))}
	for part := range parts.Values() {
		switch part.WhichDirective() {
		case model_command_pb.StringTemplate_Part_InputRootAbsolutePath_case:
			docs = append(docs, Styled(RoleCallee, "${input_root_absolute_path}"))
		case model_command_pb.StringTemplate_Part_TemporaryDirectoryAbsolutePath_case:
			docs = append(docs, Styled(RoleCallee, "${temporary_directory_absolute_path}"))
		default:
			docs = append(docs, errorf("Unknown directive"))
		}
		if suffix := part.GetSuffix(); suffix != "" {
			docs = append(docs, Styled(RoleLiteral, doubleQuoteEscaper.Replace(suffix)))
		}
	}
	docs = append(docs, Styled(RoleLiteral, `"`))
	return Concat(docs...)
}

// doubleQuoteEscaper escapes characters that have a special meaning
// inside double quoted strings in POSIX shells.
var doubleQuoteEscaper = strings.NewReplacer(
	`"`, `\"`,
	`$`, `\$`,
	`\`, `\\`,
	"`", "\\`",
)

// renderArgumentNode renders a node of the B-tree containing the
// arguments of a command. Leaves are rendered as the string template
// they contain, while parent nodes are rendered as a link.
func renderArgumentNode(node model_core.Message[model_command_pb.Command_ArgumentNodeView, object.LocalReference]) Doc {
	switch node.Message.WhichLevel() {
	case model_core_btree_pb.Node_Leaf_case:
		return renderStringTemplate(node.Message.GetLeaf())
	case model_core_btree_pb.Node_Parent_case:
		return fieldReferenceLink(
			model_core.Nested(node, node.Message.GetParent().GetReference()),
			argumentNodeParentFullName, "reference",
			Styled(RoleDim, "<more arguments>"),
		)
	default:
		return errorf("Unknown argument level")
	}
}

// renderArgumentList renders the nodes of the B-tree containing the
// arguments of a command as a shell command line, so that it can be
// pasted into a shell. If the command line does not fit on a single
// line, each argument is placed on a separate line, using backslashes
// to continue the command line. As is common in shell scripts, the
// arguments following the first are indented by four spaces. These
// are emitted as text, as opposed to increasing the indentation level,
// so that they are retained when the command line is copied.
func renderArgumentList(nodes model_core.Message[[]model_command_pb.Command_ArgumentNodeView, object.LocalReference]) Doc {
	if len(nodes.Message) == 0 {
		return Styled(RoleLiteral, "''")
	}
	var continuation []Doc
	for _, node := range nodes.Message[1:] {
		continuation = append(
			continuation,
			IfBroken(Text(" \\"), Text("")),
			Line(),
			IfBroken(Text("    "), Text("")),
			renderArgumentNode(model_core.Nested(nodes, node)),
		)
	}
	return Group(
		Concat(
			renderArgumentNode(model_core.Nested(nodes, nodes.Message[0])),
			Concat(continuation...),
		),
	)
}

// renderEnvironmentVariableList renders the nodes of the B-tree
// containing the environment variables of a command as a sequence of
// shell "export" statements. Parent nodes are rendered as a comment
// linking to the node, labeled with the name of the first environment
// variable contained in it.
func renderEnvironmentVariableList(nodes model_core.Message[[]model_command_pb.EnvironmentVariableListView, object.LocalReference]) Doc {
	rows := make([][]Doc, 0, len(nodes.Message))
	for _, node := range nodes.Message {
		switch node.WhichLevel() {
		case model_core_btree_pb.Node_Leaf_case:
			environmentVariable := node.GetLeaf()
			rows = append(rows, []Doc{
				Concat(
					Styled(RoleCallee, "export"),
					Text(" "+environmentVariable.GetName()+"="),
					renderStringTemplate(environmentVariable.GetValue()),
				),
			})
		case model_core_btree_pb.Node_Parent_case:
			parent := node.GetParent()
			rows = append(rows, []Doc{
				fieldReferenceLink(
					model_core.Nested(nodes, parent.GetReference()),
					environmentVariableListParentFullName, "reference",
					Styled(RoleDim, "# "+parent.GetSummary().GetFirstName()+"…"),
				),
			})
		default:
			rows = append(rows, []Doc{errorf("Unknown environment variable level")})
		}
	}
	return CompactTable([]TableColumn{{Name: "Environment variables"}}, rows)
}

// executionPhaseNames contains the names of the phases of an action
// that ExecutionTimings describes, in order.
var executionPhaseNames = [...]string{"Setup", "Execution", "Output capture"}

// renderExecutionTimings renders the timings of an action as a table
// containing the start time and duration of each phase the worker
// reached. It returns nil if the start of the action is not set, so
// that the raw message is displayed instead.
func renderExecutionTimings(timings model_command_pb.ExecutionTimingsView) Doc {
	workerStart, ok := timings.GetWorkerStartTimestamp().Time()
	if !ok {
		return nil
	}
	phaseBoundaries := []time.Time{workerStart}
	for _, timestamp := range [...]wellknown.TimestampView{
		timings.GetExecutionStartTimestamp(),
		timings.GetExecutionCompletedTimestamp(),
		timings.GetOutputsCapturedTimestamp(),
	} {
		t, ok := timestamp.Time()
		if !ok {
			break
		}
		phaseBoundaries = append(phaseBoundaries, t)
	}

	rows := make([][]Doc, 0, len(executionPhaseNames)+1)
	for i, phaseName := range executionPhaseNames {
		if i >= len(phaseBoundaries) {
			break
		}
		start := Styled(RoleLiteral, formatTime(phaseBoundaries[i]))
		if i+1 == len(phaseBoundaries) {
			// The worker did not report the end of this
			// phase.
			rows = append(rows, []Doc{Text(phaseName), start, Styled(RoleDim, "unknown")})
			break
		}
		duration := phaseBoundaries[i+1].Sub(phaseBoundaries[i])
		rows = append(rows, []Doc{
			Text(phaseName),
			start,
			Styled(RoleLiteral, formatDuration(int64(duration/time.Second), int32(duration%time.Second))),
		})
		if virtualExecutionDuration := timings.GetVirtualExecutionDuration(); i == 1 && virtualExecutionDuration.IsSet() {
			// Show which part of the execution phase was
			// spent without reads from storage outstanding.
			rows = append(rows, []Doc{
				Styled(RoleDim, "Execution, not reading storage"),
				Text(""),
				Styled(RoleLiteral, formatDuration(virtualExecutionDuration.GetSeconds(), virtualExecutionDuration.GetNanos())),
			})
		}
	}
	return CompactTable(
		[]TableColumn{
			{Name: "Phase"},
			{Name: "Start"},
			{Name: "Duration", AlignRight: true},
		},
		rows,
	)
}
