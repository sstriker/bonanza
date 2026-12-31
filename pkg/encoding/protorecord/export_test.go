package protorecord

// AppendReferencePresenceMask is a reference implementation of the
// presence mask encoding, exported for use by external tests.
var AppendReferencePresenceMask = appendReferencePresenceMask

// ValidatableMessage is the constraint for the types of messages that
// ValidateMessageField() can validate, exported for use by external
// tests.
type ValidatableMessage[TView any] = validatableMessage[TView]
