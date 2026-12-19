package op

import (
	"reflect"
)

// Attachment represents an out-of-band binary payload (such as a rendered PNG
// page image) returned alongside an operation's compact JSON metadata.
type Attachment struct {
	MIME string
	Data []byte
}

// AttachmentCarrier is implemented by operation output types that carry an
// out-of-band binary attachment. The op registry extracts the attachment into
// InvokeResult.Attachment while encoding only exported JSON metadata fields.
type AttachmentCarrier interface {
	OpAttachment() *Attachment
}

var attachmentCarrierType = reflect.TypeOf((*AttachmentCarrier)(nil)).Elem()

func typeCarriesAttachment(t reflect.Type) bool {
	if t == nil {
		return false
	}
	if t.Implements(attachmentCarrierType) {
		return true
	}
	if t.Kind() != reflect.Pointer && reflect.PointerTo(t).Implements(attachmentCarrierType) {
		return true
	}
	return false
}

func extractAttachment[Out any](out Out) *Attachment {
	if c, ok := any(out).(AttachmentCarrier); ok {
		return cloneAttachment(c.OpAttachment())
	}
	if c, ok := any(&out).(AttachmentCarrier); ok {
		return cloneAttachment(c.OpAttachment())
	}
	return nil
}

func cloneAttachment(a *Attachment) *Attachment {
	if a == nil || len(a.Data) == 0 {
		return nil
	}
	return &Attachment{
		MIME: a.MIME,
		Data: a.Data,
	}
}
