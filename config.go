// Package webdav implements an external-channel WebDAV clipboard sync backend
// compatible with the SyncClipboard WebDAV document layout.
package webdav

//go:generate go run ./cmd/schema settings.schema.json

// Config defines the user-configurable settings for a WebDAV sync instance.
type Config struct {
	Endpoint          string `json:"endpoint" title:"WebDAV URL" description:"Base URL of the WebDAV directory (for example https://dav.jianguoyun.com/dav/clipboard)." required:"true" minLength:"1" maxLength:"2048" order:"1" group:"Connection"`
	Username          string `json:"username,omitempty" title:"Username" description:"Optional HTTP Basic Auth username." maxLength:"256" order:"2" group:"Connection"`
	Password          string `json:"password,omitempty" title:"Password" description:"Optional HTTP Basic Auth password." secret:"true" widget:"password" maxLength:"512" order:"3" group:"Connection"`
	AllowInsecureHTTP bool   `json:"allow_insecure_http" title:"Allow HTTP (non-TLS)" description:"Allow plaintext http:// endpoints outside loopback." required:"true" default:"false" order:"4" group:"Connection"`
	ChannelName       string `json:"channel_name" title:"Channel name" description:"Local external channel name registered via 'unic device channel-add'." required:"true" default:"\"webdav\"" minLength:"1" maxLength:"64" order:"5" group:"Sync"`
	PollIntervalSec   int    `json:"poll_interval_sec" title:"Poll interval (seconds)" description:"Idle poll interval in seconds; active windows automatically poll at 500ms." required:"true" default:"3" minimum:"1" maximum:"300" order:"6" group:"Sync"`
	RequestTimeoutSec int    `json:"request_timeout_sec" title:"Request timeout (seconds)" description:"Per-request HTTP timeout." required:"true" default:"15" minimum:"1" maximum:"120" order:"7" group:"Sync"`
}
