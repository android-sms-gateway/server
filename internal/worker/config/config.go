package config

import (
	"time"

	"github.com/android-sms-gateway/server/internal/config"
)

type Config struct {
	Tasks    Tasks           `yaml:"tasks"`
	Database config.Database `yaml:"database"`
	HTTP     config.HTTP     `yaml:"http"`
	Storage  config.Storage  `yaml:"storage"` // attachment blob store location
}

type Tasks struct {
	MessagesHashing MessagesHashing `yaml:"messages_hashing"`
	MessagesCleanup MessagesCleanup `yaml:"messages_cleanup"`
	DevicesCleanup  DevicesCleanup  `yaml:"devices_cleanup"`
	TokensCleanup   TokensCleanup   `yaml:"tokens_cleanup"`
	InboxCleanup    InboxCleanup    `yaml:"inbox_cleanup"`
	AttachmentSweep AttachmentSweep `yaml:"attachment_sweep"`
}
type MessagesHashing struct {
	Interval Duration `yaml:"interval" envconfig:"TASKS__MESSAGES_HASHING__INTERVAL"`
}

type MessagesCleanup struct {
	Interval Duration `yaml:"interval" envconfig:"TASKS__MESSAGES_CLEANUP__INTERVAL"`
	MaxAge   Duration `yaml:"max_age"  envconfig:"TASKS__MESSAGES_CLEANUP__MAX_AGE"`
}

type DevicesCleanup struct {
	Interval Duration `yaml:"interval" envconfig:"TASKS__DEVICES_CLEANUP__INTERVAL"`
	MaxAge   Duration `yaml:"max_age"  envconfig:"TASKS__DEVICES_CLEANUP__MAX_AGE"`
}

type TokensCleanup struct {
	Interval Duration `yaml:"interval" envconfig:"TASKS__TOKENS_CLEANUP__INTERVAL"`
	MaxAge   Duration `yaml:"max_age"  envconfig:"TASKS__TOKENS_CLEANUP__MAX_AGE"`
}

type InboxCleanup struct {
	Interval Duration `yaml:"interval" envconfig:"TASKS__INBOX_CLEANUP__INTERVAL"`
	MaxAge   Duration `yaml:"max_age"  envconfig:"TASKS__INBOX_CLEANUP__MAX_AGE"`
}

// AttachmentSweep controls the orphan-blob sweep: how often the store is
// scanned, and how long an unreferenced blob is kept before deletion.
type AttachmentSweep struct {
	Interval Duration `yaml:"interval" envconfig:"TASKS__ATTACHMENT_SWEEP__INTERVAL"`
	Grace    Duration `yaml:"grace"    envconfig:"TASKS__ATTACHMENT_SWEEP__GRACE"`
}

func Default() Config {
	//nolint:exhaustruct_v5,mnd,goconst // default values
	return Config{
		Tasks: Tasks{
			MessagesHashing: MessagesHashing{
				Interval: Duration(7 * 24 * time.Hour),
			},
			MessagesCleanup: MessagesCleanup{
				Interval: Duration(24 * time.Hour),
				MaxAge:   Duration(30 * 24 * time.Hour),
			},
			DevicesCleanup: DevicesCleanup{
				Interval: Duration(24 * time.Hour),
				MaxAge:   Duration(365 * 24 * time.Hour),
			},
			TokensCleanup: TokensCleanup{
				Interval: Duration(24 * time.Hour),
				MaxAge:   Duration(1 * time.Hour),
			},
			InboxCleanup: InboxCleanup{
				Interval: Duration(24 * time.Hour),
				MaxAge:   Duration(30 * 24 * time.Hour),
			},
			AttachmentSweep: AttachmentSweep{
				Interval: Duration(24 * time.Hour),
				Grace:    Duration(24 * time.Hour),
			},
		},
		Database: config.Database{
			Host:         "localhost",
			Port:         3306,
			User:         "sms",
			Password:     "sms",
			Database:     "sms",
			Timezone:     "UTC",
			Debug:        false,
			MaxOpenConns: 0,
			MaxIdleConns: 0,
		},
		HTTP: config.HTTP{
			Listen:  "127.0.0.1:3000",
			Proxies: []string{},
		},
		Storage: config.Storage{
			URL: "", // external storage opt-in: empty keeps every attachment inline in the database
		},
	}
}
