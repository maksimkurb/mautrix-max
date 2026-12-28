package connector

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf16"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"

	"github.com/maksimkurb/mautrix-max/pkg/maxgo"
)

const waveBars = 80

var errTextTooLong = bridgev2.WrapErrorInStatus(errors.New("the message is too long for MAX")).
	WithErrorAsMessage().WithIsCertain(true).WithSendNotice(true).WithErrorReason(event.MessageStatusUnsupported)

// target returns the connection and the chat ID for a request from Matrix.
func (c *Client) target(portal *bridgev2.Portal) (*maxgo.Client, int64, error) {
	conn, err := c.connection()
	if err != nil {
		return nil, 0, err
	}
	chatID, err := parseChatID(portal.ID)
	return conn, chatID, err
}

func makeMaxText(content *event.MessageEventContent) (string, []maxgo.Element, error) {
	text, elements := fromMatrix(content)
	if len(utf16.Encode([]rune(text))) > maxTextLength {
		return "", nil, errTextTooLong
	}
	return text, elements, nil
}

// HandleMatrixMessage implements [bridgev2.NetworkAPI].
func (c *Client) HandleMatrixMessage(ctx context.Context, msg *bridgev2.MatrixMessage) (*bridgev2.MatrixMessageResponse, error) {
	conn, chatID, err := c.target(msg.Portal)
	if err != nil {
		return nil, err
	}
	out := &maxgo.OutgoingMessage{}
	if msg.ReplyTo != nil {
		if out.ReplyTo, err = parseMessageID(msg.ReplyTo.ID); err != nil {
			return nil, err
		}
	}
	content := msg.Content
	switch {
	case content.MsgType.IsText():
		out.Text, out.Elements, err = makeMaxText(content)
		if content.MsgType == event.MsgEmote {
			out.Text, out.Elements = "* "+out.Text, shift(out.Elements, 2)
		}
	case content.MsgType.IsMedia() || msg.Event.Type == event.EventSticker:
		if content.FileName != "" && content.FileName != content.Body {
			out.Text, out.Elements, err = makeMaxText(content)
		}
		if err == nil {
			out.Attach, err = c.uploadMedia(ctx, conn, msg)
		}
	default:
		err = bridgev2.ErrUnsupportedMessageType
	}
	if err != nil {
		return nil, err
	}
	sent, err := conn.Send(ctx, chatID, out)
	if err != nil {
		return nil, wrapSendError(err)
	}
	return &bridgev2.MatrixMessageResponse{DB: &database.Message{
		ID:        makeMessageID(chatID, sent.ID),
		SenderID:  makeUserID(c.selfID),
		Timestamp: sent.Time,
		Metadata:  &MessageMetadata{UpdateTime: sent.UpdateTime},
	}}, nil
}

func shift(elements []maxgo.Element, offset int) []maxgo.Element {
	for i := range elements {
		elements[i].From += offset
	}
	return elements
}

// wrapSendError shows the reason to the user if MAX has given one.
func wrapSendError(err error) error {
	var se *maxgo.ServerError
	if errors.As(err, &se) {
		return bridgev2.WrapErrorInStatus(err).WithErrorAsMessage().WithIsCertain(true).WithSendNotice(true)
	}
	return err
}

func (c *Client) uploadMedia(ctx context.Context, conn *maxgo.Client, msg *bridgev2.MatrixMessage) (map[string]any, error) {
	content := msg.Content
	maxSize := c.main.maxFileSize.Load()
	if content.Info != nil && int64(content.Info.Size) > maxSize {
		return nil, bridgev2.ErrMediaTooLarge
	}
	if err := c.main.mediaSlots.Acquire(ctx, 1); err != nil {
		return nil, err
	}
	defer c.main.mediaSlots.Release(1)
	ctx, cancel := context.WithTimeout(ctx, mediaTimeout)
	defer cancel()
	data, err := msg.Portal.Bridge.Bot.DownloadMedia(ctx, content.URL, content.File)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", bridgev2.ErrMediaDownloadFailed, err)
	} else if int64(len(data)) > maxSize {
		return nil, bridgev2.ErrMediaTooLarge
	}
	name := content.FileName
	if name == "" {
		name = content.Body
	}
	name = cleanFileName(name)
	// The type is detected from the content, because the one in the event may be wrong.
	mimeType, _, _ := strings.Cut(http.DetectContentType(data), ";")
	var attach map[string]any
	switch {
	case content.MsgType != event.MsgFile && slices.Contains([]string{"image/jpeg", "image/png", "image/webp", "image/gif"}, mimeType):
		attach, err = conn.UploadPhoto(ctx, data, mimeType)
	case content.MsgType == event.MsgVideo:
		attach, err = conn.UploadVideo(ctx, data, name)
	case content.MSC3245Voice != nil && mimeType == "application/ogg":
		// Voice messages in other formats are sent as files, so that no converter is needed.
		duration, wave := voiceInfo(content)
		attach, err = conn.UploadVoice(ctx, data, duration, wave)
	default:
		attach, err = conn.UploadFile(ctx, data, name)
	}
	if err != nil {
		return nil, wrapSendError(fmt.Errorf("failed to upload file: %w", err))
	}
	return attach, nil
}

func voiceInfo(content *event.MessageEventContent) (time.Duration, []byte) {
	var duration int
	if content.Info != nil {
		duration = content.Info.Duration
	}
	wave := make([]byte, waveBars)
	if audio := content.MSC1767Audio; audio != nil {
		if duration == 0 {
			duration = audio.Duration
		}
		if len(audio.Waveform) > 0 {
			for i := range wave {
				value := audio.Waveform[i*len(audio.Waveform)/len(wave)]
				wave[i] = byte(min(max(value, 0), 1024) * 127 / 1024)
			}
		}
	}
	return time.Duration(max(duration, 0)) * time.Millisecond, wave
}

// HandleMatrixEdit implements [bridgev2.EditHandlingNetworkAPI].
func (c *Client) HandleMatrixEdit(ctx context.Context, msg *bridgev2.MatrixEdit) error {
	conn, chatID, err := c.target(msg.Portal)
	if err != nil {
		return err
	}
	msgID, err := parseMessageID(msg.EditTarget.ID)
	if err != nil {
		return err
	}
	content := msg.Content
	var text string
	var elements []maxgo.Element
	if !content.MsgType.IsMedia() || (content.FileName != "" && content.FileName != content.Body) {
		if text, elements, err = makeMaxText(content); err != nil {
			return err
		}
	}
	edited, err := conn.Edit(ctx, chatID, msgID, text, elements)
	if err != nil {
		return wrapSendError(err)
	}
	if edited != nil && edited.UpdateTime != 0 {
		msg.EditTarget.Metadata = &MessageMetadata{UpdateTime: edited.UpdateTime}
	}
	return nil
}

// HandleMatrixMessageRemove implements [bridgev2.RedactionHandlingNetworkAPI].
func (c *Client) HandleMatrixMessageRemove(ctx context.Context, msg *bridgev2.MatrixMessageRemove) error {
	conn, chatID, err := c.target(msg.Portal)
	if err != nil {
		return err
	}
	msgID, err := parseMessageID(msg.TargetMessage.ID)
	if err != nil {
		return err
	}
	return wrapSendError(conn.Delete(ctx, chatID, msgID))
}

// PreHandleMatrixReaction implements [bridgev2.ReactionHandlingNetworkAPI].
func (c *Client) PreHandleMatrixReaction(_ context.Context, msg *bridgev2.MatrixReaction) (bridgev2.MatrixReactionPreResponse, error) {
	return bridgev2.MatrixReactionPreResponse{
		SenderID:     networkid.UserID(makeUserID(c.selfID)),
		Emoji:        maxgo.NormalizeEmoji(msg.Content.RelatesTo.Key),
		MaxReactions: 1,
	}, nil
}

// HandleMatrixReaction implements [bridgev2.ReactionHandlingNetworkAPI].
func (c *Client) HandleMatrixReaction(ctx context.Context, msg *bridgev2.MatrixReaction) (*database.Reaction, error) {
	err := c.react(ctx, msg.Portal, msg.TargetMessage.ID, msg.PreHandleResp.Emoji)
	if err != nil {
		return nil, err
	}
	return &database.Reaction{}, nil
}

// HandleMatrixReactionRemove implements [bridgev2.ReactionHandlingNetworkAPI].
func (c *Client) HandleMatrixReactionRemove(ctx context.Context, msg *bridgev2.MatrixReactionRemove) error {
	return c.react(ctx, msg.Portal, msg.TargetReaction.MessageID, "")
}

func (c *Client) react(ctx context.Context, portal *bridgev2.Portal, target networkid.MessageID, emoji string) error {
	conn, chatID, err := c.target(portal)
	if err != nil {
		return err
	}
	msgID, err := parseMessageID(target)
	if err != nil {
		return err
	}
	return wrapSendError(conn.React(ctx, chatID, msgID, emoji))
}

// HandleMatrixReadReceipt implements [bridgev2.ReadReceiptHandlingNetworkAPI].
func (c *Client) HandleMatrixReadReceipt(ctx context.Context, msg *bridgev2.MatrixReadReceipt) error {
	conn, chatID, err := c.target(msg.Portal)
	if err != nil {
		return err
	}
	target := msg.ExactMessage
	if target == nil {
		target, err = msg.Portal.Bridge.DB.Message.GetLastPartAtOrBeforeTime(ctx, msg.Portal.PortalKey, msg.ReadUpTo)
		if err != nil || target == nil {
			return err
		}
	}
	msgID, err := parseMessageID(target.ID)
	if err != nil {
		return err
	}
	return conn.MarkRead(ctx, chatID, msgID, target.Timestamp)
}

// HandleMatrixTyping implements [bridgev2.TypingHandlingNetworkAPI].
func (c *Client) HandleMatrixTyping(ctx context.Context, msg *bridgev2.MatrixTyping) error {
	if !msg.IsTyping {
		return nil
	}
	conn, chatID, err := c.target(msg.Portal)
	if err != nil {
		return err
	}
	return conn.Typing(ctx, chatID)
}
