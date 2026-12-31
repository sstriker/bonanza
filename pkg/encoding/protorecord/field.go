package protorecord

import (
	"errors"
	"fmt"
)

// Repeated fields of records are stored in a form that depends on the
// number of values they hold:
//
//   - A field holding no values is absent.
//   - A field holding a single value is stored as if the field were
//     singular, having field layout FieldLayoutValueWithoutLinks or
//     FieldLayoutLinkOrMessageWithLinks.
//   - A field holding two or more strings, byte sequences or messages
//     is stored in the list layout, having field layout
//     FieldLayoutListOfFlaggedElements.
//   - A field holding two or more links or other scalar values, apart
//     from booleans, is stored in the packed layout, having field layout
//     FieldLayoutPackedScalarsOrLinks.
//
// Bool fields are an exception. They store their values as a bitmask
// (see AppendBitmask), having field layout FieldLayoutValueWithoutLinks,
// regardless of how many values they hold.
//
// This ensures that every value has exactly one encoding, and that a
// field holding a single value is encoded identically to its singular
// counterpart. Fields can therefore be changed from singular to
// repeated. Singular fields accept values stored in the list or packed
// layout as well, in which case the last value is used. This permits
// changing fields from repeated to singular, as is the case for the
// Protobuf wire format.

var (
	errSingletonList   = errors.New("list contains fewer than two elements, meaning it should have been stored as a single element")
	errSingletonPacked = errors.New("packed list contains fewer than two values, meaning it should have been stored as a single value")
)

// GetRecordFieldWithLayout returns the region and field layout of the payload
// of a field contained in a validated record. The boolean return value
// indicates whether the field is present.
func GetRecordFieldWithLayout(r Region, num FieldNumber) (Region, FieldLayout, bool) {
	b := r.Raw()
	if len(b) == 0 {
		return Region{}, FieldLayoutValueWithoutLinks, false
	}
	if c := b[0]; isSingleField(c) {
		if uint64(c)&RecordFieldBit(num) == 0 {
			return Region{}, FieldLayoutValueWithoutLinks, false
		}
		field := readSingleField(r, b)
		return field.Region, field.Layout, true
	}
	h := readRecordHeader(b)
	i, ok := h.fieldIndex(num)
	if !ok {
		return Region{}, FieldLayoutValueWithoutLinks, false
	}
	return r.nested(h.fieldSpan(b, i)), h.fieldLayout(b, i), true
}

// GetRecordSingularField returns the payload of a singular field
// holding a scalar value contained in a validated record. If the field
// holds multiple values, as it was written using a schema in which the
// field is repeated, the last value is returned.
func GetRecordSingularField(r Region, num FieldNumber) ([]byte, bool) {
	payload, layout, ok := GetRecordFieldWithLayout(r, num)
	switch layout {
	case FieldLayoutListOfFlaggedElements:
		l := NewValidatedList(payload)
		return l.At(l.count - 1).Raw(), true
	case FieldLayoutPackedScalarsOrLinks:
		p := readPacked(payload)
		return p.At(p.count - 1), true
	default:
		return payload.Raw(), ok
	}
}

// ValidateFieldElements validates the payload of a field holding one
// or more strings, byte sequences or messages, calling a function to
// validate each of them. It is used by generated code for both
// singular and repeated fields.
func ValidateFieldElements(payload Region, layout FieldLayout, validateElement func(index int, element Region, hasLinks bool) error) error {
	switch layout {
	case FieldLayoutValueWithoutLinks, FieldLayoutLinkOrMessageWithLinks:
		return validateElement(0, payload, layout == FieldLayoutLinkOrMessageWithLinks)
	case FieldLayoutListOfFlaggedElements:
		l, err := parseFieldList(payload)
		if err != nil {
			return err
		}
		for i := range l.count {
			if err := validateElement(i, l.At(i), l.elementHasLinks(i)); err != nil {
				return elementError(i, err)
			}
		}
		return nil
	default:
		return elementsLayoutError(layout)
	}
}

// parseFieldList validates the header of the list stored in a field
// holding two or more strings, byte sequences or messages.
func parseFieldList(payload Region) (List, error) {
	l, err := ParseList(payload)
	if err != nil {
		return List{}, err
	}
	if l.count < 2 {
		return List{}, errSingletonList
	}
	return l, nil
}

// elementError annotates an error that occurred while validating an
// element of a list.
func elementError(index int, err error) error {
	return fmt.Errorf("element %d: %w", index, err)
}

// elementsLayoutError returns an error indicating that a field has a
// field layout that can't be used to store strings, byte sequences or
// messages.
func elementsLayoutError(layout FieldLayout) error {
	return fmt.Errorf("field has field layout %d, while a single element or a list was expected", layout)
}

// ValidatePackedField validates the payload of a field holding one or
// more scalar values, other than strings and byte sequences. A single
// value is validated using validateSingle, while values contained in a
// packed list are validated using validatePacked. It is used by
// generated code for both singular and repeated fields.
func ValidatePackedField(payload []byte, layout FieldLayout, width PackedWidth, validateSingle, validatePacked func([]byte) error) error {
	switch layout {
	case FieldLayoutValueWithoutLinks:
		return validateSingle(payload)
	case FieldLayoutPackedScalarsOrLinks:
		h, err := parsePacked(payload, width)
		if err != nil {
			return err
		}
		if h.count < 2 {
			return errSingletonPacked
		}
		for i := range h.count {
			if err := validatePacked(h.valueAt(payload, i)); err != nil {
				return fmt.Errorf("value %d: %w", i, err)
			}
		}
		return nil
	default:
		return fmt.Errorf("field has field layout %d, while a single value or a packed list was expected", layout)
	}
}

// ValidateBoolField validates the payload of a singular or repeated
// bool field. Its values are stored as a bitmask (see AppendBitmask),
// even if it holds a single value. These fields never contain links.
func ValidateBoolField(payload []byte, layout FieldLayout) error {
	if layout != FieldLayoutValueWithoutLinks {
		return FieldLayoutError(layout, FieldLayoutValueWithoutLinks)
	}
	switch {
	case len(payload) == 0 || payload[len(payload)-1] == 0:
		return errors.New("bitmask of booleans does not end with a bit indicating its length")
	case BitmaskLen(payload) == 0:
		return errors.New("bitmask of booleans does not hold any values, meaning the field must be omitted")
	default:
		return nil
	}
}

// NewRepeatedMessageFromValidatedField creates a RepeatedMessage that
// provides access to the elements of a repeated message field contained
// in a validated record. It is used by generated code.
func NewRepeatedMessageFromValidatedField[T RepeatedMessageElement[T]](m Message, num FieldNumber) RepeatedMessage[T] {
	return RepeatedMessage[T]{repeatedList: newRepeatedListFromValidatedField(m, num)}
}

// validatableMessage is the constraint for the types of messages that
// ValidateMessageField() can validate. It is implemented by all
// generated views.
type validatableMessage[TView any] interface {
	ParsableView[TView]
	ContainsLinks() bool
	ScalarShape() ScalarShape
}

// ValidateMessageField validates the elements of a field holding
// messages, and checks that the flags indicating whether elements
// contain links match their contents. As messages of any type may
// contain links in fields that are unknown to the schema, the contents
// of each element are inspected. It is used by generated code.
//
// Elements of lists that have the shape returned by ScalarShape() only
// need to have their value validated. All others are parsed, including
// ones whose value is invalid, so that the same error is returned.
//
// It does not call ValidateFieldElements(), as calling Parse() through
// a callback makes validating messages measurably slower.
func ValidateMessageField[TView validatableMessage[TView]](payload Region, layout FieldLayout, maximumDepth, linkTableSize int) error {
	switch layout {
	case FieldLayoutValueWithoutLinks, FieldLayoutLinkOrMessageWithLinks:
		return validateMessage[TView](payload, layout == FieldLayoutLinkOrMessageWithLinks, maximumDepth, linkTableSize)
	case FieldLayoutListOfFlaggedElements:
		return validateMessageList[TView](payload, maximumDepth, linkTableSize)
	default:
		return elementsLayoutError(layout)
	}
}

// validateMessageList validates the messages stored in a field holding
// two or more of them. It is not part of ValidateMessageField(), as the
// size of its stack frame makes validating single messages slower.
func validateMessageList[TView validatableMessage[TView]](payload Region, maximumDepth, linkTableSize int) error {
	l, err := parseFieldList(payload)
	if err != nil {
		return err
	}
	// Messages containing links don't have a shape. Only obtain it
	// once it is needed, as lists often solely consist of such
	// messages (e.g., parent nodes of B-trees).
	var shape ScalarShape
	shapeObtained := false
	for i := range l.count {
		element, hasLinks := l.At(i), l.elementHasLinks(i)
		if !hasLinks {
			if !shapeObtained {
				var zero TView
				shape = zero.ScalarShape()
				shapeObtained = true
			}
			if shape.matches(element.Raw(), maximumDepth) {
				continue
			}
		}
		if err := validateMessage[TView](element, hasLinks, maximumDepth, linkTableSize); err != nil {
			return elementError(i, err)
		}
	}
	return nil
}

// validateMessage validates a single message stored in a field, given
// whether it is flagged as containing links.
func validateMessage[TView validatableMessage[TView]](message Region, flagged bool, maximumDepth, linkTableSize int) error {
	var zero TView
	view, err := zero.Parse(message, maximumDepth, linkTableSize)
	if err != nil {
		return err
	}
	if flagged != view.ContainsLinks() {
		return ErrLinkFlagMismatch
	}
	return nil
}
