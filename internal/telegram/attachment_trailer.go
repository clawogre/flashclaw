package telegram

import "flashclaw/internal/artifact"

const (
	attachmentMarker   = artifact.Marker
	maxAttachmentFiles = 3
	maxAttachmentBytes = 16 << 20
)

type outboundAttachment struct {
	kind, path, caption string
}

func attachmentTrailer(reply string) (string, []outboundAttachment, bool) {
	body, directives, invalid := artifact.Trailer(reply, maxAttachmentFiles)
	var files []outboundAttachment
	for _, directive := range directives {
		files = append(files, outboundAttachment{directive.Kind, directive.Path, directive.Caption})
	}
	return body, files, invalid
}
