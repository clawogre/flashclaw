package telegram

import "flashclaw/internal/artifact"

const attachmentMarker = artifact.Marker

type outboundAttachment struct {
	kind, path, caption string
}

func attachmentTrailer(reply string) (string, []outboundAttachment, bool) {
	body, directives, invalid := artifact.Trailer(reply, 0)
	var files []outboundAttachment
	for _, directive := range directives {
		files = append(files, outboundAttachment{directive.Kind, directive.Path, directive.Caption})
	}
	return body, files, invalid
}
