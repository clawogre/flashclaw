package sqlite

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"regexp"
)

var feishuInboundRef = regexp.MustCompile(`^media/inbound/[0-9]{6}_[0-9]{6}/[^/]+$`)

// FeishuDataRoot returns the borrowed shared staging root for an authorized
// Feishu conversation. Use the channel session to register file ownership.
func (s *ChannelSession) FeishuDataRoot(ctx context.Context) (*os.Root, error) {
	if s.History.identity.Channel != "feishu" || s.dataRoot == nil {
		return nil, ErrNotFound
	}
	if err := s.History.check(ctx, s.Key); err != nil {
		return nil, err
	}
	return s.dataRoot, nil
}

// SaveFeishuFile records the triggering message in the conversation's media
// catalog. Its reference is relative to the shared Feishu data root.
func (s *ChannelSession) SaveFeishuFile(ctx context.Context, message, ref string) error {
	root, err := s.FeishuDataRoot(ctx)
	if err != nil {
		return err
	}
	if !fs.ValidPath(ref) || !feishuInboundRef.MatchString(ref) {
		return fmt.Errorf("invalid Feishu inbound file reference")
	}
	if err := syncMediaFile(root, ref); err != nil {
		return err
	}
	return s.History.store.saveMedia(ctx, s.History.scope, nil, []MediaPart{
		{MessageKey: message, Kind: "document", FileRef: &ref},
	})
}

func (s *ChannelSession) checkFeishuFile(ctx context.Context, message string, part int) error {
	if s.dataRoot == nil {
		return ErrNotFound
	}
	ref, err := s.History.store.attachmentRef(ctx, s.History.scope, message, part)
	if err != nil {
		return err
	}
	if !feishuInboundRef.MatchString(ref) {
		return ErrNotFound
	}
	f, err := openMediaFile(s.dataRoot, ref)
	if err != nil {
		return err
	}
	return f.Close()
}
