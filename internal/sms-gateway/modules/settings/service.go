package settings

import (
	"fmt"

	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/events"
	"go.uber.org/fx"
	"go.uber.org/zap"
)

type ServiceParams struct {
	fx.In

	Config     Config
	Repository *Repository

	EventsSvc *events.Service

	Logger *zap.Logger
}

type Service struct {
	config    Config
	settings  *Repository
	eventsSvc *events.Service
	logger    *zap.Logger
}

func NewService(params ServiceParams) *Service {
	return &Service{
		config:   params.Config,
		settings: params.Repository,

		eventsSvc: params.EventsSvc,

		logger: params.Logger.Named("service"),
	}
}

func (s *Service) GetSettings(userID string, public bool) (map[string]any, error) {
	settings, err := s.settings.GetSettings(userID)
	if err != nil {
		return nil, err
	}

	if !public {
		return settings.Settings, nil
	}

	return filterMap(settings.Settings, rulesPublic)
}

func (s *Service) UpdateSettings(userID string, settings map[string]any) (map[string]any, error) {
	filtered, err := s.prepareSettings(settings)
	if err != nil {
		return nil, err
	}

	updatedSettings, err := s.settings.UpdateSettings(NewDeviceSettings(userID, filtered))
	if err != nil {
		return nil, err
	}

	s.notifyDevices(userID)

	return filterMap(updatedSettings.Settings, rulesPublic)
}

func (s *Service) ReplaceSettings(userID string, settings map[string]any) (map[string]any, error) {
	filtered, err := s.prepareSettings(settings)
	if err != nil {
		return nil, err
	}

	updated, err := s.settings.ReplaceSettings(NewDeviceSettings(userID, filtered))
	if err != nil {
		return nil, err
	}

	s.notifyDevices(userID)

	return filterMap(updated.Settings, rulesPublic)
}

// prepareSettings applies the mode-conditional field policy and returns the
// whitelist-filtered map for storage. Generic shape/tag validation is the
// handler's job (BodyParserValidator); this layer owns only what depends on
// the deployment mode: webhooks.signing_key and encryption.passphrase are
// private-mode only, while gateway.cloud_url and gateway.private_token are
// server-configuration secrets and rejected in both modes.
//
// The mode check runs on the filtered map — the exact value that gets
// stored — not on a separately decoded struct: Go's struct decoding matches
// JSON keys case-insensitively, so a duplicate case-variant key set to null
// could hide a real value from a struct-based check while the raw map kept
// and saved it.
func (s *Service) prepareSettings(settings map[string]any) (map[string]any, error) {
	filtered, err := filterMap(settings, rules)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidSettings, err)
	}

	if !s.config.PrivateMode {
		if hasNonNilField(filtered, "encryption", "passphrase") {
			return nil, fmt.Errorf("%w: encryption.passphrase is private-mode only", ErrInvalidSettings)
		}
		if hasNonNilField(filtered, "webhooks", "signing_key") {
			return nil, fmt.Errorf("%w: webhooks.signing_key is private-mode only", ErrInvalidSettings)
		}
	}

	return filtered, nil
}

func hasNonNilField(m map[string]any, section, field string) bool {
	sec, ok := m[section].(map[string]any)
	if !ok {
		return false
	}

	v, ok := sec[field]

	return ok && v != nil
}

// notifyDevices asynchronously notifies all the user's devices.
func (s *Service) notifyDevices(userID string) {
	go func(userID string) {
		if err := s.eventsSvc.Notify(userID, nil, events.NewSettingsUpdatedEvent()); err != nil {
			s.logger.Error("failed to notify devices", zap.Error(err))
		}
	}(userID)
}
