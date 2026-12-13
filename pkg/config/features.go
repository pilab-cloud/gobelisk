package config

import (
	"fmt"
	"strconv"
	"strings"
)

// MOHConfig controls Music on Hold playback on held calls and queues (GOBELISK-56).
type MOHConfig struct {
	Enabled   bool   `yaml:"enabled"`
	AudioFile string `yaml:"audio_file"`
}

// AnnouncementConfig defines an audio announcement destination (GOBELISK-57).
type AnnouncementConfig struct {
	Name       string `yaml:"name"`
	AudioFile  string `yaml:"audio_file"`
	Text       string `yaml:"text"`
	Voice      string `yaml:"voice"`
	Next       string `yaml:"next"`
	EarlyMedia bool   `yaml:"early_media"`
}

// PagingConfig defines a one-way or duplex paging/intercom group (GOBELISK-16).
type PagingConfig struct {
	Name      string   `yaml:"name"`
	Members   []string `yaml:"members"`
	Duplex    bool     `yaml:"duplex"`
	AlertInfo string   `yaml:"alert_info"`
}

// DISAConfig controls Direct Inward System Access and Callback (GOBELISK-17).
type DISAConfig struct {
	Enabled              bool   `yaml:"enabled"`
	PIN                  string `yaml:"pin"`
	CallerID             string `yaml:"callerid"`
	MaxDigits            int    `yaml:"max_digits"`
	CallbackDelaySeconds int    `yaml:"callback_delay_seconds"`
	CallbackDestination  string `yaml:"callback_destination"`
}

// VoicemailConfig configures per-extension voicemail, MWI, and email delivery
// (GOBELISK-31 .. GOBELISK-36).
type VoicemailConfig struct {
	Enabled        bool              `yaml:"enabled"`
	Dir            string            `yaml:"dir"`
	MaxSeconds     int               `yaml:"max_seconds"`
	RetentionDays  int               `yaml:"retention_days"`
	MWIEnabled     *bool             `yaml:"mwi_enabled"`
	SMTPHost       string            `yaml:"smtp_host"`
	SMTPPort       string            `yaml:"smtp_port"`
	FromEmail      string            `yaml:"from_email"`
	MailboxEmails  map[string]string `yaml:"mailbox_emails"`
	MailboxPINs    map[string]string `yaml:"mailbox_pins"`
	Greetings      map[string]string `yaml:"greetings"`
	AttachAudio    *bool             `yaml:"attach_audio"`
	TranscribeText *bool             `yaml:"transcribe"`
}

// MWI reports whether Message Waiting Indication NOTIFY is enabled (default true when voicemail enabled).
func (v VoicemailConfig) MWI() bool {
	return v.Enabled && (v.MWIEnabled == nil || *v.MWIEnabled)
}

// ConferenceConfig configures a moderated conference room (GOBELISK-37 .. GOBELISK-41).
type ConferenceConfig struct {
	Name            string `yaml:"name"`
	PIN             string `yaml:"pin"`
	AdminPIN        string `yaml:"admin_pin"`
	MaxParticipants int    `yaml:"max_participants"`
	Record          bool   `yaml:"record"`
	RecordDir       string `yaml:"record_dir"`
	MutedOnJoin     bool   `yaml:"muted_on_join"`
}

// ExtensionTemplate defines shared defaults for provisioned extensions (GOBELISK-26).
type ExtensionTemplate struct {
	Name            string   `yaml:"name"`
	PasswordPrefix  string   `yaml:"password_prefix"`
	CallWaiting     *bool    `yaml:"call_waiting"`
	AllowedNetworks []string `yaml:"allowed_networks"`
	Voicemail       bool     `yaml:"voicemail"`
}

// BulkExtensionRange expands a numeric extension range using a template (GOBELISK-26).
type BulkExtensionRange struct {
	Template string `yaml:"template"`
	Start    int    `yaml:"start"`
	End      int    `yaml:"end"`
	Password string `yaml:"password"`
}

// ProvisioningConfig configures HTTP/XML device provisioning (GOBELISK-27).
type ProvisioningConfig struct {
	Enabled    bool   `yaml:"enabled"`
	ServerHost string `yaml:"server_host"`
	SIPPort    int    `yaml:"sip_port"`
	AuthToken  string `yaml:"auth_token"`
}

// BruteForceConfig configures auth failure rate-limiting (GOBELISK-62).
type BruteForceConfig struct {
	Enabled       bool `yaml:"enabled"`
	MaxAttempts   int  `yaml:"max_attempts"`
	WindowSeconds int  `yaml:"window_seconds"`
	BanSeconds    int  `yaml:"ban_seconds"`
}

// ExpandExtensionTemplates materializes bulk_extensions into Auth.Users,
// Features.CallWaitingExtensions, and Security.ExtensionNetworks.
func (c *Config) ExpandExtensionTemplates() error {
	if c == nil || len(c.BulkExtensions) == 0 {
		return nil
	}
	byName := make(map[string]ExtensionTemplate, len(c.ExtensionTemplates))
	for _, tpl := range c.ExtensionTemplates {
		if tpl.Name != "" {
			byName[tpl.Name] = tpl
		}
	}
	if c.Auth.Users == nil {
		c.Auth.Users = make(map[string]string)
	}
	for _, r := range c.BulkExtensions {
		if r.End < r.Start {
			return fmt.Errorf("bulk_extensions: end (%d) < start (%d)", r.End, r.Start)
		}
		if r.End-r.Start > 10000 {
			return fmt.Errorf("bulk_extensions: range %d..%d exceeds 10000", r.Start, r.End)
		}
		tpl, ok := byName[r.Template]
		if !ok && r.Template != "" {
			return fmt.Errorf("bulk_extensions: unknown template %q", r.Template)
		}
		for n := r.Start; n <= r.End; n++ {
			ext := strconv.Itoa(n)
			pw := r.Password
			if pw == "" && tpl.PasswordPrefix != "" {
				pw = tpl.PasswordPrefix + ext
			}
			if pw != "" {
				if _, exists := c.Auth.Users[ext]; !exists {
					c.Auth.Users[ext] = pw
				}
			}
			if tpl.CallWaiting != nil {
				if c.Features.CallWaitingExtensions == nil {
					c.Features.CallWaitingExtensions = make(map[string]bool)
				}
				if _, exists := c.Features.CallWaitingExtensions[ext]; !exists {
					c.Features.CallWaitingExtensions[ext] = *tpl.CallWaiting
				}
			}
			if len(tpl.AllowedNetworks) > 0 {
				if c.Security.ExtensionNetworks == nil {
					c.Security.ExtensionNetworks = make(map[string][]string)
				}
				if _, exists := c.Security.ExtensionNetworks[ext]; !exists {
					c.Security.ExtensionNetworks[ext] = append([]string(nil), tpl.AllowedNetworks...)
				}
			}
		}
	}
	return nil
}

// Announcement looks up an announcement by name.
func (c *Config) Announcement(name string) *AnnouncementConfig {
	if c == nil {
		return nil
	}
	for i := range c.Announcements {
		if strings.EqualFold(c.Announcements[i].Name, name) {
			return &c.Announcements[i]
		}
	}
	return nil
}

// PagingGroup looks up a paging group by name.
func (c *Config) PagingGroup(name string) *PagingConfig {
	if c == nil {
		return nil
	}
	for i := range c.PagingGroups {
		if strings.EqualFold(c.PagingGroups[i].Name, name) {
			return &c.PagingGroups[i]
		}
	}
	return nil
}

// Conference looks up a conference config by room name.
func (c *Config) Conference(name string) *ConferenceConfig {
	if c == nil {
		return nil
	}
	for i := range c.Conferences {
		if strings.EqualFold(c.Conferences[i].Name, name) {
			return &c.Conferences[i]
		}
	}
	return nil
}
