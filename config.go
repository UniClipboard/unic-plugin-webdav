// Package webdav implements an external-channel WebDAV clipboard sync backend
// compatible with the SyncClipboard WebDAV document layout.
package webdav

//go:generate go run ./cmd/schema settings.schema.json

// Config defines the user-configurable settings for a WebDAV sync instance.
type Config struct {
	Endpoint          string `json:"endpoint" title:"WebDAV URL" description:"Base URL of the WebDAV directory (for example https://dav.jianguoyun.com/dav/clipboard)." required:"true" minLength:"1" maxLength:"2048" order:"1" group:"Connection" i18n:"{\"zh-CN\":{\"title\":\"WebDAV 地址\",\"description\":\"WebDAV 同步目录 URL（例如 https://dav.jianguoyun.com/dav/clipboard）。\",\"group\":\"连接设置\"}}"`
	Username          string `json:"username,omitempty" title:"Username" description:"Optional HTTP Basic Auth username." maxLength:"256" order:"2" group:"Connection" i18n:"{\"zh-CN\":{\"title\":\"用户名\",\"description\":\"可选的 HTTP Basic 认证用户名（如坚果云账号邮箱）。\",\"group\":\"连接设置\"}}"`
	Password          string `json:"password,omitempty" title:"Password" description:"Optional HTTP Basic Auth password." secret:"true" widget:"password" maxLength:"512" order:"3" group:"Connection" i18n:"{\"zh-CN\":{\"title\":\"密码 / 应用密码\",\"description\":\"可选的 HTTP Basic 认证密码（坚果云请填写应用密码）。\",\"group\":\"连接设置\"}}"`
	AllowInsecureHTTP bool   `json:"allow_insecure_http" title:"Allow HTTP (non-TLS)" description:"Allow plaintext http:// endpoints outside loopback." required:"true" default:"false" order:"4" group:"Connection" i18n:"{\"zh-CN\":{\"title\":\"允许非加密 HTTP\",\"description\":\"允许连接非本机回环的明文 http:// 地址。\",\"group\":\"连接设置\"}}"`
	ChannelName       string `json:"channel_name" title:"Channel name" description:"Local external channel name registered via 'unic device channel-add'." required:"true" default:"\"webdav\"" minLength:"1" maxLength:"64" order:"5" group:"Sync" i18n:"{\"zh-CN\":{\"title\":\"渠道名称\",\"description\":\"通过 unic device channel-add 注册的本地外部渠道名称。\",\"group\":\"同步设置\"}}"`
	PollIntervalSec   int    `json:"poll_interval_sec" title:"Poll interval (seconds)" description:"Idle poll interval in seconds; active windows automatically poll at 500ms." required:"true" default:"3" minimum:"1" maximum:"300" order:"6" group:"Sync" i18n:"{\"zh-CN\":{\"title\":\"空闲轮询间隔（秒）\",\"description\":\"空闲时的轮询周期；活跃窗口内会自动切换为 500ms 高频轮询。\",\"group\":\"同步设置\"}}"`
	RequestTimeoutSec int    `json:"request_timeout_sec" title:"Request timeout (seconds)" description:"Per-request HTTP timeout." required:"true" default:"15" minimum:"1" maximum:"120" order:"7" group:"Sync" i18n:"{\"zh-CN\":{\"title\":\"请求超时（秒）\",\"description\":\"单次 WebDAV HTTP 请求的超时时间。\",\"group\":\"同步设置\"}}"`
}
