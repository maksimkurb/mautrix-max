// Package connector connects the mautrix bridge framework to MAX.
package connector

import (
	"context"
	_ "embed"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"text/template"
	"time"

	up "go.mau.fi/util/configupgrade"
	"golang.org/x/sync/semaphore"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/commands"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"

	"github.com/maksimkurb/mautrix-max/pkg/maxgo"
)

//go:embed example-config.yaml
var exampleConfig string

// Config is the network-specific part of the bridge config.
type Config struct {
	DisplaynameTemplate string `yaml:"displayname_template"`
	SyncAllChats        bool   `yaml:"sync_all_chats"`
	MaxGroupMembers     int    `yaml:"max_group_members"`

	displayname *template.Template
}

func upgradeConfig(helper up.Helper) {
	helper.Copy(up.Str, "displayname_template")
	helper.Copy(up.Bool, "sync_all_chats")
	helper.Copy(up.Int, "max_group_members")
}

type displaynameParams struct {
	Name string
	ID   int64
}

// FormatDisplayname returns the name for a ghost.
func (c *Config) FormatDisplayname(name string, id int64) string {
	var buf strings.Builder
	if err := c.displayname.Execute(&buf, displaynameParams{Name: name, ID: id}); err != nil {
		return name
	}
	return strings.TrimSpace(buf.String())
}

// Connector implements [bridgev2.NetworkConnector] for MAX.
type Connector struct {
	Bridge *bridgev2.Bridge
	Config Config

	maxFileSize atomic.Int64
	// Files are kept in memory so that decrypted media never gets to the disk. This limits how many are at once.
	mediaSlots *semaphore.Weighted
}

var (
	_ bridgev2.NetworkConnector            = (*Connector)(nil)
	_ bridgev2.ConfigValidatingNetwork     = (*Connector)(nil)
	_ bridgev2.MaxFileSizeingNetwork       = (*Connector)(nil)
	_ bridgev2.IdentifierValidatingNetwork = (*Connector)(nil)
)

const (
	defaultMaxFileSize = 50 << 20
	hardMaxFileSize    = 100 << 20
	parallelMedia      = 4
	mediaTimeout       = 2 * time.Minute
)

// Init implements [bridgev2.NetworkConnector].
func (m *Connector) Init(bridge *bridgev2.Bridge) {
	m.Bridge = bridge
	m.maxFileSize.Store(defaultMaxFileSize)
	m.mediaSlots = semaphore.NewWeighted(parallelMedia)
	bridge.Commands.(*commands.Processor).AddHandlers(cmdListChats, cmdCreatePortal, cmdSyncChats, cmdNoSudo, cmdNoBridge)
}

// Start implements [bridgev2.NetworkConnector].
func (m *Connector) Start(_ context.Context) error {
	return nil
}

// GetName implements [bridgev2.NetworkConnector].
func (m *Connector) GetName() bridgev2.BridgeName {
	return bridgev2.BridgeName{
		DisplayName:          "MAX",
		NetworkURL:           "https://max.ru",
		NetworkID:            "max",
		BeeperBridgeType:     "github.com/maksimkurb/mautrix-max",
		DefaultPort:          29342,
		DefaultCommandPrefix: "!max",
	}
}

// GetConfig implements [bridgev2.NetworkConnector].
func (m *Connector) GetConfig() (string, any, up.Upgrader) {
	return exampleConfig, &m.Config, up.SimpleUpgrader(upgradeConfig)
}

// ValidateConfig implements [bridgev2.ConfigValidatingNetwork].
func (m *Connector) ValidateConfig() (err error) {
	m.Config.displayname, err = template.New("displayname").Parse(m.Config.DisplaynameTemplate)
	if err != nil {
		return fmt.Errorf("invalid displayname_template: %w", err)
	}
	return nil
}

// SetMaxFileSize implements [bridgev2.MaxFileSizeingNetwork].
func (m *Connector) SetMaxFileSize(size int64) {
	m.maxFileSize.Store(min(size, hardMaxFileSize))
}

// GetCapabilities implements [bridgev2.NetworkConnector].
func (m *Connector) GetCapabilities() *bridgev2.NetworkGeneralCapabilities {
	return &bridgev2.NetworkGeneralCapabilities{
		TypingRepeatInterval: 5 * time.Second,
		DeleteAllParts:       true,
		Provisioning: bridgev2.ProvisioningCapabilities{
			ResolveIdentifier: bridgev2.ResolveIdentifierCapabilities{
				CreateDM:    true,
				LookupPhone: true,
			},
		},
	}
}

// GetBridgeInfoVersion implements [bridgev2.NetworkConnector].
func (m *Connector) GetBridgeInfoVersion() (info, capabilities int) {
	return 1, 1
}

var ghostIDRegex = regexp.MustCompile(`^(c?[1-9]\d{0,18})$`)

// ValidateUserID implements [bridgev2.IdentifierValidatingNetwork].
func (m *Connector) ValidateUserID(id networkid.UserID) bool {
	return ghostIDRegex.MatchString(string(id))
}

// UserLoginMetadata is saved for every login.
type UserLoginMetadata struct {
	Token    string `json:"token"`
	DeviceID string `json:"device_id"`
	// LastSeen is the last time the account was known to be connected, in milliseconds.
	// Messages since then are fetched after connecting.
	LastSeen int64 `json:"last_seen,omitempty"`
	// SyncAllChats overrides the config option if set.
	SyncAllChats *bool `json:"sync_all_chats,omitempty"`
}

// MessageMetadata is saved for every message.
type MessageMetadata struct {
	// UpdateTime is the time of the last known edit. It's used to ignore edits that are already bridged.
	UpdateTime int64 `json:"update_time,omitempty"`
}

// GetDBMetaTypes implements [bridgev2.NetworkConnector].
func (m *Connector) GetDBMetaTypes() database.MetaTypes {
	return database.MetaTypes{
		UserLogin: func() any { return &UserLoginMetadata{} },
		Message:   func() any { return &MessageMetadata{} },
	}
}

// LoadUserLogin implements [bridgev2.NetworkConnector].
func (m *Connector) LoadUserLogin(_ context.Context, login *bridgev2.UserLogin) error {
	selfID, err := strconv.ParseInt(string(login.ID), 10, 64)
	if err != nil {
		return fmt.Errorf("malformed login ID: %w", err)
	}
	login.Client = &Client{
		main:   m,
		login:  login,
		meta:   login.Metadata.(*UserLoginMetadata),
		selfID: selfID,
		chats:  make(map[int64]*maxgo.Chat),
		users:  make(map[int64]*maxgo.User),
	}
	return nil
}

func (m *Connector) capabilities(canPost bool) *event.RoomFeatures {
	files := event.FileFeatureMap{}
	for _, msgType := range []event.MessageType{
		event.MsgImage, event.MsgVideo, event.MsgAudio, event.MsgFile, event.CapMsgVoice, event.CapMsgSticker, event.CapMsgGIF,
	} {
		files[msgType] = &event.FileFeatures{
			MimeTypes: map[string]event.CapabilitySupportLevel{"*/*": event.CapLevelFullySupported},
			Caption:   event.CapLevelFullySupported,
			MaxSize:   m.maxFileSize.Load(),
		}
	}
	files[event.CapMsgVoice].MimeTypes = map[string]event.CapabilitySupportLevel{
		"audio/ogg": event.CapLevelFullySupported,
		"*/*":       event.CapLevelPartialSupport,
	}
	id := "ru.max.capabilities.2026_12_28"
	if !canPost {
		id += "+readonly"
	}
	return &event.RoomFeatures{
		ID: id,
		Formatting: event.FormattingFeatureMap{
			event.FmtBold: event.CapLevelFullySupported, event.FmtItalic: event.CapLevelFullySupported,
			event.FmtUnderline: event.CapLevelFullySupported, event.FmtStrikethrough: event.CapLevelFullySupported,
			event.FmtInlineCode: event.CapLevelFullySupported, event.FmtCodeBlock: event.CapLevelFullySupported,
			event.FmtInlineLink: event.CapLevelFullySupported, event.FmtBlockquote: event.CapLevelPartialSupport,
		},
		File:                files,
		MaxTextLength:       maxTextLength,
		LocationMessage:     event.CapLevelRejected,
		Reply:               event.CapLevelFullySupported,
		Edit:                event.CapLevelFullySupported,
		Delete:              event.CapLevelFullySupported,
		Reaction:            event.CapLevelFullySupported,
		ReactionCount:       1,
		ReadReceipts:        true,
		TypingNotifications: true,
	}
}

const maxTextLength = 4000

func makeUserID(id int64) networkid.UserID {
	return networkid.UserID(strconv.FormatInt(id, 10))
}

// makeChannelUserID returns the ID of the ghost that posts on behalf of a channel.
func makeChannelUserID(chatID int64) networkid.UserID {
	return networkid.UserID("c" + strconv.FormatInt(max(chatID, -chatID), 10))
}

func makeLoginID(id int64) networkid.UserLoginID {
	return networkid.UserLoginID(strconv.FormatInt(id, 10))
}

func parseChatID(id networkid.PortalID) (int64, error) {
	return strconv.ParseInt(string(id), 10, 64)
}

// Message IDs include the chat, because it's not known whether they're unique across chats.
func makeMessageID(chatID, messageID int64) networkid.MessageID {
	return networkid.MessageID(fmt.Sprintf("%d:%d", chatID, messageID))
}

func parseMessageID(id networkid.MessageID) (int64, error) {
	_, msgID, ok := strings.Cut(string(id), ":")
	if !ok {
		return 0, fmt.Errorf("malformed message ID %q", id)
	}
	return strconv.ParseInt(msgID, 10, 64)
}
