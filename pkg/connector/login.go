package connector

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/status"

	"github.com/maksimkurb/mautrix-max/pkg/maxgo"
)

const (
	loginFlowQR = "qr"

	stepQR       = "ru.max.login.qr"
	stepPassword = "ru.max.login.password"
	stepComplete = "ru.max.login.complete"

	// How many QR codes are shown before giving up. Each one lives for two minutes.
	maxQRCodes = 5
)

// GetLoginFlows implements [bridgev2.NetworkConnector].
func (m *Connector) GetLoginFlows() []bridgev2.LoginFlow {
	flow := bridgev2.LoginFlow{ID: loginFlowQR}
	flow.Name.Text = "QR code"
	flow.Description.Text = "Scan a QR code with the MAX app"
	return []bridgev2.LoginFlow{flow}
}

// CreateLogin implements [bridgev2.NetworkConnector].
func (m *Connector) CreateLogin(_ context.Context, user *bridgev2.User, flowID string) (bridgev2.LoginProcess, error) {
	if flowID != loginFlowQR {
		return nil, bridgev2.ErrInvalidLoginFlowID
	}
	return &qrLogin{main: m, user: user, deviceID: uuid.NewString()}, nil
}

type qrLogin struct {
	main     *Connector
	user     *bridgev2.User
	deviceID string

	client     *maxgo.Client
	qr         *maxgo.QRLogin
	shown      int
	passwordID string
}

var (
	_ bridgev2.LoginProcessDisplayAndWait = (*qrLogin)(nil)
	_ bridgev2.LoginProcessUserInput      = (*qrLogin)(nil)
)

func (l *qrLogin) Start(ctx context.Context) (*bridgev2.LoginStep, error) {
	var err error
	l.client, err = maxgo.Dial(ctx, maxgo.Options{
		DeviceID: l.deviceID,
		Log:      l.user.Log.With().Str("component", "max login").Logger(),
	})
	if err != nil {
		return nil, err
	}
	step, err := l.showQR(ctx)
	if err != nil {
		l.Cancel()
	}
	return step, err
}

func (l *qrLogin) Cancel() {
	if l.client != nil {
		l.client.Close()
	}
}

func (l *qrLogin) showQR(ctx context.Context) (*bridgev2.LoginStep, error) {
	if l.shown >= maxQRCodes {
		return nil, bridgev2.ErrLoginTimedOut
	}
	l.shown++
	var err error
	if l.qr, err = l.client.RequestQR(ctx); err != nil {
		return nil, fmt.Errorf("failed to get QR code: %w", err)
	}
	step := &bridgev2.LoginStep{
		Type:   bridgev2.LoginStepTypeDisplayAndWait,
		StepID: stepQR,
		DisplayAndWaitParams: &bridgev2.LoginDisplayAndWaitParams{
			Type: bridgev2.LoginDisplayTypeQR,
			Data: l.qr.Link,
		},
	}
	step.Instructions.Text = "Scan the QR code in the MAX app: Settings → Devices → Sign in with QR code"
	return step, nil
}

// Wait implements [bridgev2.LoginProcessDisplayAndWait].
func (l *qrLogin) Wait(ctx context.Context) (step *bridgev2.LoginStep, err error) {
	defer func() {
		if err != nil {
			l.Cancel()
		}
	}()
	ticker := time.NewTicker(l.qr.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-l.client.Done():
			return nil, bridgev2.ErrLoginDisconnected
		case <-ticker.C:
		}
		if time.Now().After(l.qr.Expires) {
			return l.showQR(ctx)
		}
		approved, err := l.client.CheckQR(ctx, l.qr)
		if err != nil {
			var se *maxgo.ServerError
			if errors.As(err, &se) {
				// The code has expired on the server.
				return l.showQR(ctx)
			}
			return nil, err
		} else if approved {
			res, err := l.client.FinishQR(ctx, l.qr)
			if err != nil {
				return nil, fmt.Errorf("failed to finish login: %w", err)
			}
			return l.handleAuth(ctx, res)
		}
	}
}

// SubmitUserInput implements [bridgev2.LoginProcessUserInput].
func (l *qrLogin) SubmitUserInput(ctx context.Context, input map[string]string) (*bridgev2.LoginStep, error) {
	if l.passwordID == "" {
		return nil, errors.New("password wasn't requested")
	}
	res, err := l.client.CheckPassword(ctx, l.passwordID, input["password"])
	var se *maxgo.ServerError
	if errors.As(err, &se) {
		return l.passwordStep(fmt.Sprintf("%v. Try again.", se)), nil
	} else if err != nil {
		l.Cancel()
		return nil, err
	}
	return l.handleAuth(ctx, res)
}

// deleteRoomsOf removes all rooms of a MAX account.
func (m *Connector) deleteRoomsOf(ctx context.Context, loginID networkid.UserLoginID) error {
	portals, err := m.Bridge.GetAllPortals(ctx)
	if err != nil {
		return err
	}
	portals = slices.DeleteFunc(portals, func(portal *bridgev2.Portal) bool { return portal.Receiver != loginID })
	bridgev2.DeleteManyPortals(ctx, portals, func(portal *bridgev2.Portal, _ bool, deleteErr error) {
		zerolog.Ctx(ctx).Err(deleteErr).Stringer("room_id", portal.MXID).Msg("Failed to remove room of a previous login")
		err = deleteErr
	})
	return err
}

func (l *qrLogin) passwordStep(instructions string) *bridgev2.LoginStep {
	field := bridgev2.LoginInputDataField{Type: bridgev2.LoginInputFieldTypePassword, ID: "password"}
	field.Name.Text = "Password"
	step := &bridgev2.LoginStep{
		Type:            bridgev2.LoginStepTypeUserInput,
		StepID:          stepPassword,
		UserInputParams: &bridgev2.LoginUserInputParams{Fields: []bridgev2.LoginInputDataField{field}},
	}
	step.Instructions.Text = instructions
	return step
}

func (l *qrLogin) handleAuth(ctx context.Context, res *maxgo.AuthResult) (*bridgev2.LoginStep, error) {
	if res.Token == "" {
		l.passwordID = res.PasswordID
		text := "Your account has a two-factor password. Enter it to continue."
		if res.PasswordHint != "" {
			text += " Hint: " + res.PasswordHint
		}
		return l.passwordStep(text), nil
	}
	defer l.Cancel()
	data, err := l.client.Login(ctx, res.Token)
	if err != nil {
		return nil, fmt.Errorf("failed to log in: %w", err)
	}
	saved := false
	defer func() {
		if !saved {
			// Don't leave a session in MAX that nobody uses.
			_ = l.client.Logout(context.WithoutCancel(ctx))
		}
	}()
	meta := &UserLoginMetadata{Token: res.Token, DeviceID: l.deviceID}
	loginID := makeLoginID(data.Self.ID)
	old, err := l.main.Bridge.GetExistingUserLoginByID(ctx, loginID)
	if err != nil {
		return nil, fmt.Errorf("failed to check for an existing login: %w", err)
	}
	if old != nil && old.UserMXID == l.user.MXID {
		// Logging in again after the session has expired must not reset the user's choice of chats.
		if oldClient, ok := old.Client.(*Client); ok {
			meta.SyncAllChats = oldClient.syncAllChatsOverride()
			oldClient.endSession(ctx)
			meta.LastSeen = oldClient.meta.LastSeen
		}
	} else {
		if old != nil {
			old.Delete(ctx, status.BridgeState{StateEvent: status.StateLoggedOut, Reason: "LOGIN_OVERRIDDEN_ANOTHER_USER"},
				bridgev2.DeleteOpts{LogoutRemote: true, BlockingCleanup: true})
		}
		// Rooms belong to the MAX account. If another Matrix user had it before,
		// they would keep getting its messages in the old rooms.
		if err = l.main.deleteRoomsOf(ctx, loginID); err != nil {
			return nil, fmt.Errorf("failed to remove old rooms of the account: %w", err)
		}
	}
	login, err := l.user.NewLogin(ctx, &database.UserLogin{
		ID:            loginID,
		RemoteName:    data.Self.Name,
		RemoteProfile: status.RemoteProfile{Name: data.Self.Name},
		Metadata:      meta,
	}, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to save login: %w", err)
	}
	saved = true
	// The account can only be used through one connection with the same device ID.
	l.client.Close()
	go login.Client.Connect(login.Log.WithContext(l.main.Bridge.BackgroundCtx))
	step := &bridgev2.LoginStep{
		Type:           bridgev2.LoginStepTypeComplete,
		StepID:         stepComplete,
		CompleteParams: &bridgev2.LoginCompleteParams{UserLoginID: login.ID, UserLogin: login},
	}
	step.Instructions.Text = "Successfully logged in as " + data.Self.Name +
		".\n\nUse `list-chats` to see your chats and `create-portal <chat ID>` to bridge one of them, " +
		"or `sync-chats all` to bridge all of them."
	return step, nil
}
