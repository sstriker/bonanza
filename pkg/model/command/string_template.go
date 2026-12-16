package command

import (
	"fmt"
	"strings"

	"bonanza.build/pkg/encoding/protorecord"
	model_command_pb "bonanza.build/pkg/proto/model/command"
)

// NewPlainStringTemplate creates a StringTemplate message that does not
// contain any directives, meaning that it expands to the provided
// string.
func NewPlainStringTemplate(value string) protorecord.Built[model_command_pb.StringTemplateView] {
	return (&model_command_pb.StringTemplateBuilder{}).SetPrefix(value).Build()
}

// ExpandStringTemplate returns the string that a StringTemplate message
// expands to. The absolute path of the input root directory is obtained
// by calling getInputRootAbsolutePath. This function is only called if
// the StringTemplate contains directives that need it, so that callers
// can defer obtaining it until it is actually needed.
//
// StringTemplates that refer to the temporary directory of an action
// cannot be expanded, as that directory is created by the worker for
// each action.
func ExpandStringTemplate(template model_command_pb.StringTemplateView, getInputRootAbsolutePath func() (string, error)) (string, error) {
	var sb strings.Builder
	sb.WriteString(template.GetPrefix())
	for index, part := range template.GetParts().All() {
		switch part.WhichDirective() {
		case model_command_pb.StringTemplate_Part_InputRootAbsolutePath_case:
			inputRootAbsolutePath, err := getInputRootAbsolutePath()
			if err != nil {
				return "", err
			}
			sb.WriteString(inputRootAbsolutePath)
		case model_command_pb.StringTemplate_Part_TemporaryDirectoryAbsolutePath_case:
			// The temporary directory is created by the worker
			// for each action, meaning its path is only known
			// while executing an action.
			return "", fmt.Errorf("part at index %d refers to the temporary directory of an action, which is only known while the action executes", index)
		default:
			return "", fmt.Errorf("part at index %d does not contain a known directive", index)
		}
		sb.WriteString(part.GetSuffix())
	}
	return sb.String(), nil
}
