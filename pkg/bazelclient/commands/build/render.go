package build

import (
	"slices"
	"strings"

	"bonanza.build/pkg/bazelclient/formatted"
	"bonanza.build/pkg/encoding/protorecord/reflection"
	model_core "bonanza.build/pkg/model/core"
	model_evaluation "bonanza.build/pkg/model/evaluation"
	"bonanza.build/pkg/model/render"
	"bonanza.build/pkg/storage/object"
)

// messageFormatter converts Protobuf messages to formatted text that
// can be written to the terminal, either as JSON or pretty printed.
type messageFormatter struct {
	renderer render.Renderer
	// If set, references to objects are emitted as clickable links
	// to the object page of the Bonanza Browser.
	browser *browserLinker
	// Path components of the object page that precede the
	// reference of the object.
	objectPathPrefix []string
}

func (mf *messageFormatter) message(m model_core.Message[reflection.DynamicMessage, object.LocalReference]) render.Doc {
	return mf.renderer.Message(m)
}

// formatSingleLine lays out a document on a single line.
func (mf *messageFormatter) formatSingleLine(doc render.Doc) formatted.Node {
	blocks := render.Layout(doc, render.LayoutOptions{SingleLine: true})
	parts := make([]formatted.Node, 0, len(blocks))
	for i, block := range blocks {
		if i > 0 {
			parts = append(parts, formatted.Text(" "))
		}
		if block.Table == nil {
			parts = append(parts, mf.formatSegments(block.Segments))
		} else {
			// Tables cannot be displayed on a single line.
			// Display all rows, separated by semicolons.
			for j, row := range block.Table.Rows {
				if j > 0 {
					parts = append(parts, formatted.Text("; "))
				}
				for k, cell := range row {
					if k > 0 {
						parts = append(parts, formatted.Text(" "))
					}
					parts = append(parts, mf.formatSegments(cell))
				}
			}
		}
	}
	return formatted.Join(parts...)
}

// FormatDoc lays out a document across multiple lines of a given
// width, and converts it to formatted text that can be written to the
// terminal. Syntax highlighting is applied based on the roles of the
// segments of text. Each line is terminated with a newline character.
func FormatDoc(doc render.Doc, width int, indentation string) formatted.Node {
	var mf messageFormatter
	blocks := render.Layout(doc, render.LayoutOptions{
		Width:       width,
		IndentWidth: len(indentation),
	})
	var parts []formatted.Node
	writeIndentation := func(indent int) {
		parts = append(parts, formatted.Text(strings.Repeat(indentation, indent)))
	}
	for _, block := range blocks {
		if block.Table == nil {
			if len(block.Segments) > 0 {
				writeIndentation(block.Indent)
			}
			parts = append(parts, mf.formatSegments(block.Segments), formatted.Text("\n"))
		} else {
			// Display tables with tab separated columns.
			for _, row := range block.Table.Rows {
				writeIndentation(block.Indent)
				for k, cell := range row {
					if k > 0 {
						parts = append(parts, formatted.Text("\t"))
					}
					parts = append(parts, mf.formatSegments(cell))
				}
				parts = append(parts, formatted.Text("\n"))
			}
		}
	}
	return formatted.Join(parts...)
}

func (mf *messageFormatter) formatSegments(segments []render.Segment) formatted.Node {
	parts := make([]formatted.Node, 0, len(segments))
	for _, segment := range segments {
		var node formatted.Node
		switch segment.Role {
		case render.RoleFieldName:
			node = formatted.Yellow(formatted.Text(segment.Text))
		case render.RoleLiteral:
			node = formatted.Magenta(formatted.Text(segment.Text))
		case render.RoleCallee:
			node = formatted.Blue(formatted.Text(segment.Text))
		case render.RoleDim:
			node = formatted.Gray(formatted.Text(segment.Text))
		case render.RoleReference:
			node = formatted.Cyan(formatted.Text(abbreviateReference(segment.Text)))
		case render.RoleError:
			node = formatted.Bold(formatted.Red(formatted.Text(segment.Text)))
		default:
			node = formatted.Text(segment.Text)
		}

		if segment.Link != nil {
			node = mf.formatLink(segment.Link, node)
		}
		parts = append(parts, node)
	}
	return formatted.Join(parts...)
}

// formatLink lets text link to the page of an object in the Bonanza
// Browser. If the location of the Bonanza Browser is not known, the text
// is returned as is.
func (mf *messageFormatter) formatLink(link *render.LinkTarget, node formatted.Node) formatted.Node {
	pathComponents := slices.Concat(
		mf.objectPathPrefix,
		[]string{
			model_core.DecodableLocalReferenceToString(link.Reference),
			link.ObjectType,
		},
	)
	if linkURL, ok := mf.browser.getURL(pathComponents...); ok {
		return formatted.Link(linkURL, node)
	}
	return node
}

// formatKeyDescription converts a human readable description of an
// evaluation key to formatted text. If the description does not contain
// any of the key's fields, it is identical for all keys of the same
// type. Let it link to the first object to which the key refers. For
// actions, this makes it possible to tell them apart.
func (mf *messageFormatter) formatKeyDescription(description model_evaluation.MessageDescription, key model_core.Message[reflection.DynamicMessage, object.LocalReference]) formatted.Node {
	node := formatMessageDescription(description)
	for _, segment := range description.Segments {
		if segment.IsField {
			return node
		}
	}
	for _, block := range render.Layout(mf.message(key), render.LayoutOptions{SingleLine: true}) {
		rows := [][][]render.Segment{{block.Segments}}
		if block.Table != nil {
			rows = block.Table.Rows
		}
		for _, row := range rows {
			for _, cell := range row {
				for _, segment := range cell {
					if segment.Link != nil {
						return mf.formatLink(segment.Link, node)
					}
				}
			}
		}
	}
	return node
}

// abbreviateReference shortens a quoted reference to an object. As
// references are long and look random, displaying them in full adds
// little value. If the terminal supports it, the full reference can
// still be accessed by following the link.
func abbreviateReference(s string) string {
	const maximumLength = 8
	if inner, ok := strings.CutPrefix(s, "\""); ok {
		if inner, ok := strings.CutSuffix(inner, "\""); ok && len(inner) > maximumLength+3 {
			return "\"" + inner[:maximumLength] + "...\""
		}
	}
	return s
}
