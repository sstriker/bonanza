package command

import (
	"context"
	"maps"
	"slices"
	"strings"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/wellknown"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/core/btree"
	"bonanza.build/pkg/model/core/spill"
	model_parser "bonanza.build/pkg/model/parser"
	list_pb "bonanza.build/pkg/proto/encoding/protorecord/list"
	model_command_pb "bonanza.build/pkg/proto/model/command"

	"github.com/buildbarn/bb-storage/pkg/filesystem/path"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// pathPatternChild is a child of a PathPattern under construction.
type pathPatternChild[TMetadata model_core.ReferenceMetadata] struct {
	name    path.Component
	pattern model_core.PatchedMessage[protorecord.Built[model_command_pb.PathPatternView], TMetadata]
}

// NewPathPatternMatchingEverything returns a PathPattern message that
// matches a path, and if it is a directory, all of its children.
func NewPathPatternMatchingEverything[TMetadata model_core.ReferenceMetadata]() model_core.PatchedMessage[protorecord.Built[model_command_pb.PathPatternView], TMetadata] {
	return model_core.NewSimplePatchedMessage[TMetadata]((&model_command_pb.PathPatternBuilder{}).Build())
}

// newPathPattern creates a PathPattern message, given its children
// sorted by name. The children are stored in a B-tree, whose root is
// spilled into a separate object if the pattern is large. If no
// children are provided, the pattern matches everything. Ownership of
// the patterns of the children is transferred to newPathPattern().
func newPathPattern[TMetadata model_core.ReferenceMetadata](
	ctx context.Context,
	options btree.Options[TMetadata],
	patternCreator model_core.DeterministicMessageObjectCreator[TMetadata, model_command_pb.PathPatternView],
	childListCreator model_core.DeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_command_pb.PathPattern_ChildNodeView]],
	children []pathPatternChild[TMetadata],
) (model_core.PatchedMessage[protorecord.Built[model_command_pb.PathPatternView], TMetadata], error) {
	if len(children) == 0 {
		return NewPathPatternMatchingEverything[TMetadata](), nil
	}

	childrenBuilder := btree.NewBuilder(
		ctx,
		options,
		childListCreator,
		btree.Summarizer[model_command_pb.PathPattern_ChildView, wellknown.EmptyView, struct{}](btree.NoSummarizer[model_command_pb.PathPattern_ChildView]{}),
	)
	defer childrenBuilder.Discard()
	for i, child := range children {
		if err := childrenBuilder.PushLeaf(
			model_core.NewPatchedMessage(
				*(&model_command_pb.PathPattern_ChildBuilder{}).
					SetName(child.name.String()).
					SetPattern(child.pattern.Message),
				child.pattern.Patcher,
			),
			struct{}{},
		); err != nil {
			for _, remainingChild := range children[i+1:] {
				remainingChild.pattern.Discard()
			}
			return model_core.PatchedMessage[protorecord.Built[model_command_pb.PathPatternView], TMetadata]{}, err
		}
	}
	childList, err := childrenBuilder.FinalizeList()
	if err != nil {
		return model_core.PatchedMessage[protorecord.Built[model_command_pb.PathPatternView], TMetadata]{}, err
	}

	pattern, err := spill.Build(
		ctx,
		spill.Options[TMetadata]{
			Capturer:         options.Capturer,
			MinimumSizeBytes: options.ChunkingParameters.GetMinimumSizeBytes(),
		},
		patternCreator,
		model_core.NewSimplePatchedMessage[TMetadata](&model_command_pb.PathPatternBuilder{}),
		spill.NewListField(
			(*model_command_pb.PathPatternBuilder).SetChildren,
			model_core.NewPatchedMessage(btree.BuildAll(childList.Message), childList.Patcher),
		),
	)
	if err != nil {
		return model_core.PatchedMessage[protorecord.Built[model_command_pb.PathPatternView], TMetadata]{}, err
	}
	return model_core.NewPatchedMessage(pattern.Message.Build(), pattern.Patcher), nil
}

// PrependDirectoryToPathPattern prepends the path of a directory to a
// PathPattern, by creating a pattern that only matches the directory
// with a given path, to which the provided pattern is applied.
//
// One use case for this is when a target action's command is
// computed. A PathPattern will already be present, but it does not yet
// have the "bazel-out/${configuration}/bin" path prefix.
func PrependDirectoryToPathPattern[TMetadata model_core.ReferenceMetadata](
	ctx context.Context,
	options btree.Options[TMetadata],
	patternCreator model_core.DeterministicMessageObjectCreator[TMetadata, model_command_pb.PathPatternView],
	childListCreator model_core.DeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_command_pb.PathPattern_ChildNodeView]],
	directoryPath path.ComponentPath,
	pattern model_core.PatchedMessage[protorecord.Built[model_command_pb.PathPatternView], TMetadata],
) (model_core.PatchedMessage[protorecord.Built[model_command_pb.PathPatternView], TMetadata], error) {
	for _, component := range slices.Backward(directoryPath) {
		var err error
		pattern, err = newPathPattern(ctx, options, patternCreator, childListCreator, []pathPatternChild[TMetadata]{{
			name:    component,
			pattern: pattern,
		}})
		if err != nil {
			return model_core.PatchedMessage[protorecord.Built[model_command_pb.PathPatternView], TMetadata]{}, err
		}
	}
	return pattern, nil
}

// PathPatternSet is a set of relative paths that should be captured by a
// remote worker after execution of an action completes.
type PathPatternSet[TMetadata model_core.ReferenceMetadata] struct {
	children map[path.Component]*PathPatternSet[TMetadata]
	included bool
}

// Add a relative path to the set. If the path is empty, everything is
// included.
func (s *PathPatternSet[TMetadata]) Add(p path.ComponentPath) {
	for _, component := range p {
		sChild, ok := s.children[component]
		if !ok {
			if s.children == nil {
				s.children = map[path.Component]*PathPatternSet[TMetadata]{}
			}
			sChild = &PathPatternSet[TMetadata]{}
			s.children[component] = sChild
		}
		s = sChild
	}
	s.included = true
}

// Build converts the set of relative paths to a PathPattern message that
// can be embedded in a Command message, which is to be processed by a
// remote worker.
func (s *PathPatternSet[TMetadata]) Build(
	ctx context.Context,
	options btree.Options[TMetadata],
	patternCreator model_core.DeterministicMessageObjectCreator[TMetadata, model_command_pb.PathPatternView],
	childListCreator model_core.DeterministicMessageObjectCreator[TMetadata, list_pb.ListView[model_command_pb.PathPattern_ChildNodeView]],
) (model_core.PatchedMessage[protorecord.Built[model_command_pb.PathPatternView], TMetadata], error) {
	if s.included {
		return NewPathPatternMatchingEverything[TMetadata](), nil
	}
	if len(s.children) == 0 {
		panic("leaf path should have been included in the path pattern set")
	}

	children := make([]pathPatternChild[TMetadata], 0, len(s.children))
	for _, name := range slices.SortedFunc(maps.Keys(s.children), func(a, b path.Component) int {
		return strings.Compare(a.String(), b.String())
	}) {
		pattern, err := s.children[name].Build(ctx, options, patternCreator, childListCreator)
		if err != nil {
			for _, child := range children {
				child.pattern.Discard()
			}
			return model_core.PatchedMessage[protorecord.Built[model_command_pb.PathPatternView], TMetadata]{}, err
		}
		children = append(children, pathPatternChild[TMetadata]{
			name:    name,
			pattern: pattern,
		})
	}
	return newPathPattern(ctx, options, patternCreator, childListCreator, children)
}

// PathPatternGetChildren returns the children of a path pattern,
// sorted by name. If the pattern matches everything, nil is returned.
// Patterns that don't match everything always have at least one child.
func PathPatternGetChildren[TReference any](
	ctx context.Context,
	patternReader model_parser.MessageObjectReader[TReference, model_command_pb.PathPatternView],
	childListReader model_parser.MessageObjectReader[TReference, list_pb.ListView[model_command_pb.PathPattern_ChildNodeView]],
	pattern model_core.Message[model_command_pb.PathPatternView, TReference],
) ([]model_core.Message[model_command_pb.PathPattern_ChildView, TReference], error) {
	if !pattern.Message.GetChildren().IsSet() {
		return nil, nil
	}
	childList, err := spill.GetList(ctx, patternReader, pattern, model_command_pb.PathPatternView.GetChildren)
	if err != nil {
		return nil, err
	}
	var children []model_core.Message[model_command_pb.PathPattern_ChildView, TReference]
	var errIter error
	for child := range btree.AllLeaves(ctx, childListReader, childList, &errIter) {
		children = append(children, child)
	}
	if errIter != nil {
		return nil, errIter
	}
	if len(children) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Path pattern has an empty list of children")
	}
	return children, nil
}
