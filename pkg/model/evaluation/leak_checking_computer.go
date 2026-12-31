package evaluation

import (
	"context"
	"fmt"
	"log"

	"bonanza.build/pkg/encoding/protorecord"
	"bonanza.build/pkg/encoding/protorecord/reflection"
	model_core "bonanza.build/pkg/model/core"
	"bonanza.build/pkg/model/render"
	model_core_pb "bonanza.build/pkg/proto/model/core"
	"bonanza.build/pkg/storage/object"
)

type leakCheckingComputer[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata] struct {
	Computer[TReference, *model_core.LeakCheckingReferenceMetadata[TMetadata]]
	keyRenderer        render.Renderer
	captureStackTraces bool
}

// NewLeakCheckingComputer creates a decorator for Computer that keeps
// track of all ReferenceMetadata objects that a call to Compute*Value()
// creates. When any computation causes ReferenceMetadata objects to
// leak, an error is reported. The registry and reference format are
// used to display the key being computed. If captureStackTraces is
// set, the stack traces at which leaked ReferenceMetadata objects were
// created are reported as well.
func NewLeakCheckingComputer[TReference object.BasicReference, TMetadata model_core.ReferenceMetadata](base Computer[TReference, *model_core.LeakCheckingReferenceMetadata[TMetadata]], registry *reflection.Registry, referenceFormat object.ReferenceFormat, captureStackTraces bool) Computer[TReference, TMetadata] {
	return &leakCheckingComputer[TReference, TMetadata]{
		Computer: base,
		keyRenderer: render.Renderer{
			Pretty:          true,
			ReferenceFormat: &referenceFormat,
			Registry:        registry,
		},
		captureStackTraces: captureStackTraces,
	}
}

func (c *leakCheckingComputer[TReference, TMetadata]) ComputeValue(ctx context.Context, key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference], e Environment[TReference, TMetadata]) (model_core.PatchedMessage[protorecord.Built[protorecord.Message], TMetadata], error) {
	return c.callBase(key, e, func(e Environment[TReference, *model_core.LeakCheckingReferenceMetadata[TMetadata]]) (model_core.PatchedMessage[protorecord.Built[protorecord.Message], *model_core.LeakCheckingReferenceMetadata[TMetadata]], error) {
		return c.Computer.ComputeValue(ctx, key, e)
	})
}

func (c *leakCheckingComputer[TReference, TMetadata]) GetIdentity(ctx context.Context, key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference], value model_core.TopLevelMessage[[]byte, TReference], e Environment[TReference, TMetadata]) (IdentityKind, model_core.PatchedMessage[protorecord.Built[protorecord.Message], TMetadata], error) {
	kind := IdentityIsUnknown
	identity, err := c.callBase(key, e, func(e Environment[TReference, *model_core.LeakCheckingReferenceMetadata[TMetadata]]) (model_core.PatchedMessage[protorecord.Built[protorecord.Message], *model_core.LeakCheckingReferenceMetadata[TMetadata]], error) {
		var identity model_core.PatchedMessage[protorecord.Built[protorecord.Message], *model_core.LeakCheckingReferenceMetadata[TMetadata]]
		var err error
		kind, identity, err = c.Computer.GetIdentity(ctx, key, value, e)
		if err == nil && kind != IdentityIsIdentifyingValue {
			// Only identifying values are returned as a
			// message.
			identity = model_core.NewSimplePatchedMessage[*model_core.LeakCheckingReferenceMetadata[TMetadata]](protorecord.Built[protorecord.Message]{})
		}
		return identity, err
	})
	if err != nil {
		return IdentityIsUnknown, model_core.PatchedMessage[protorecord.Built[protorecord.Message], TMetadata]{}, err
	}
	return kind, identity, nil
}

// callBase calls into the base computer with an environment that keeps
// track of the ReferenceMetadata objects that are created. The
// ReferenceMetadata objects of the message that is returned are
// unwrapped. An error is returned if any others leaked.
func (c *leakCheckingComputer[TReference, TMetadata]) callBase(
	key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference],
	e Environment[TReference, TMetadata],
	call func(e Environment[TReference, *model_core.LeakCheckingReferenceMetadata[TMetadata]]) (model_core.PatchedMessage[protorecord.Built[protorecord.Message], *model_core.LeakCheckingReferenceMetadata[TMetadata]], error),
) (model_core.PatchedMessage[protorecord.Built[protorecord.Message], TMetadata], error) {
	objectManager := model_core.NewLeakCheckingObjectManager(e, c.captureStackTraces)
	value, err := call(&leakCheckingEnvironment[TReference, TMetadata]{
		ObjectManager: objectManager,
		environment:   e,
	})
	if err != nil {
		if leaks := objectManager.GetCurrentValidMetadataCount(); leaks != 0 {
			c.reportLeaks(objectManager, key, leaks, err)
			return model_core.PatchedMessage[protorecord.Built[protorecord.Message], TMetadata]{}, fmt.Errorf("leaked %d metadata values after failing with error: %w", leaks, err)
		}
		return model_core.PatchedMessage[protorecord.Built[protorecord.Message], TMetadata]{}, err
	}

	// Unwrap ReferenceMetadata objects created by the base implementation.
	mappedValue := model_core.NewPatchedMessage(
		value.Message,
		model_core.MapReferencePatcherMetadata(
			value.Patcher,
			func(entry model_core.MetadataEntry[*model_core.LeakCheckingReferenceMetadata[TMetadata]]) TMetadata {
				return entry.Metadata.Unwrap()
			},
		),
	)
	if leaks := objectManager.GetCurrentValidMetadataCount(); leaks != 0 {
		c.reportLeaks(objectManager, key, leaks, nil)
		mappedValue.Discard()
		return model_core.PatchedMessage[protorecord.Built[protorecord.Message], TMetadata]{}, fmt.Errorf("leaked %d metadata values", leaks)
	}
	return mappedValue, nil
}

// reportLeaks writes the key that was being computed to the log,
// together with the stack traces at which leaked ReferenceMetadata
// objects were created, if captured.
func (c *leakCheckingComputer[TReference, TMetadata]) reportLeaks(objectManager *model_core.LeakCheckingObjectManager[TReference, TMetadata], key model_core.TopLevelMessage[model_core_pb.TopLevelAnyView, TReference], count int, err error) {
	var formattedKey string
	if decodedKey, decodeErr := model_core.UnmarshalTopLevelAny(c.keyRenderer.Registry, key); decodeErr == nil {
		// The renderer requires local references, so that it
		// can display them.
		degree := key.OutgoingReferences.GetDegree()
		outgoingReferences := make(object.OutgoingReferencesList[object.LocalReference], 0, degree)
		for i := 0; i < degree; i++ {
			outgoingReferences = append(outgoingReferences, key.OutgoingReferences.GetOutgoingReference(i).GetLocalReference())
		}
		formattedKey = render.PlainText(
			render.Layout(
				c.keyRenderer.TopLevelMessage(model_core.NewTopLevelMessage(decodedKey.Message, object.OutgoingReferences[object.LocalReference](outgoingReferences))),
				render.LayoutOptions{
					Width:       100,
					IndentWidth: 2,
				},
			),
			"  ",
		)
	} else {
		formattedKey = fmt.Sprintf("Failed to decode key: %s", decodeErr)
	}
	formattedLeaks := objectManager.FormatLeaks()
	if !c.captureStackTraces {
		formattedLeaks += "Set capture_metadata_stack_traces in the configuration to capture them.\n"
	}
	log.Printf(
		"---- START OF LEAKS ---\nLeaked %d metadata values while computing %s (error: %v):\n%s\n%s---- END OF LEAKS ---",
		count,
		key.Message.GetType().String(),
		err,
		formattedKey,
		formattedLeaks,
	)
}

// leakCheckingEnvironment is a decorator for Environment that unwraps
// ReferenceMetadata objects provided to Get*Value(). This is needed,
// because the base implementation of Environment takes ownership of any
// ReferenceMetadata objects provided to these methods.
type leakCheckingEnvironment[TReference any, TMetadata model_core.ReferenceMetadata] struct {
	model_core.ObjectManager[TReference, *model_core.LeakCheckingReferenceMetadata[TMetadata]]
	environment Environment[TReference, TMetadata]
}

func (e *leakCheckingEnvironment[TReference, TMetadata]) GetValue(key model_core.PatchedMessage[protorecord.Built[model_core_pb.TopLevelAnyView], *model_core.LeakCheckingReferenceMetadata[TMetadata]], valueUnmarshaler model_core.Unmarshaler[any]) model_core.TopLevelMessage[any, TReference] {
	return e.environment.GetValue(
		model_core.NewPatchedMessage(
			key.Message,
			model_core.MapReferencePatcherMetadata(
				key.Patcher,
				func(entry model_core.MetadataEntry[*model_core.LeakCheckingReferenceMetadata[TMetadata]]) TMetadata {
					return entry.Metadata.Unwrap()
				},
			),
		),
		valueUnmarshaler,
	)
}

func (e *leakCheckingEnvironment[TReference, TMetadata]) GetObject(key model_core.PatchedMessage[protorecord.Built[model_core_pb.TopLevelAnyView], *model_core.LeakCheckingReferenceMetadata[TMetadata]]) (any, bool) {
	return e.environment.GetObject(
		model_core.NewPatchedMessage(
			key.Message,
			model_core.MapReferencePatcherMetadata(
				key.Patcher,
				func(entry model_core.MetadataEntry[*model_core.LeakCheckingReferenceMetadata[TMetadata]]) TMetadata {
					return entry.Metadata.Unwrap()
				},
			),
		),
	)
}

func (e *leakCheckingEnvironment[TReference, TMetadata]) TaintValue() {
	e.environment.TaintValue()
}

func (e *leakCheckingEnvironment[TReference, TMetadata]) ReportProgress(progress protorecord.PayloadBuilder) {
	e.environment.ReportProgress(progress)
}
