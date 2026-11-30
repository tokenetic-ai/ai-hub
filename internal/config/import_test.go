package config

import (
	"reflect"
	"testing"
	"time"
)

func TestApplyLockedCopiesEveryExportedField(t *testing.T) {
	src := &Config{}
	v := reflect.ValueOf(src).Elem()
	for i := 0; i < v.NumField(); i++ {
		if !isConfigKey(v.Type().Field(i)) {
			continue
		}
		f := v.Field(i)
		switch f.Kind() {
		case reflect.String:
			f.SetString("x")
		case reflect.Int:
			f.SetInt(7)
		case reflect.Bool:
			f.SetBool(true)
		case reflect.Slice:
			f.Set(reflect.MakeSlice(f.Type(), 1, 1))
		case reflect.Struct:
			switch f.Type() {
			case reflect.TypeOf(TikaConf{}):
				f.Set(reflect.ValueOf(TikaConf{Enabled: true, URL: "http://tika:9998", Timeout: Duration{time.Minute}}))
			case reflect.TypeOf(CloudConf{}):
				off := false
				f.Set(reflect.ValueOf(CloudConf{Enabled: &off, BaseURL: "https://cloud.example/v1", MaxConcurrent: 2}))
			case reflect.TypeOf(WebToolsConf{}):
				users := false
				f.Set(reflect.ValueOf(WebToolsConf{MaxRounds: 4, Search: WebSearchConf{Enabled: true, URL: "http://searxng:8080",
					SafeSearch: "strict", Approve: ApproveAsk, Users: &users},
					Fetch: WebFetchConf{Enabled: true, Approve: ApproveAsk, Users: &users, MaxBytes: 1 << 20, Timeout: Duration{time.Minute}, AllowHosts: []string{"wiki.lan"}}}))
			case reflect.TypeOf(CrawlerConf{}):
				f.Set(reflect.ValueOf(CrawlerConf{Browser: CrawlBrowserConf{Enabled: true, Mode: CrawlModeAlways, PoolSize: 2, IdleStop: Duration{time.Minute}},
					Sites: CrawlSitesConf{Enabled: true, YouTube: true, ContactEmail: "a@b.example"}, API: CrawlAPIConf{Enabled: true, AllowJS: true},
					ProxyURL: "http://proxy.lan:3128", HostRPS: 2, CacheTTL: Duration{time.Hour}}))
			case reflect.TypeOf(ImageRecConf{}):
				f.Set(reflect.ValueOf(ImageRecConf{Enabled: true, Model: "qwen3.5-4b", Port: 9195, GPUIDs: []int{4}, ExtraArgs: []string{"-fa", "on"}}))
			case reflect.TypeOf(ImageGenConf{}):
				f.Set(reflect.ValueOf(ImageGenConf{Enabled: true, ServerBin: "/opt/sd-server", Port: 9196, GPUIDs: []int{3}, ExtraArgs: []string{"--flash-attn", "off"}, Timeout: Duration{time.Minute},
					LoraDir: "/srv/loras", LoRAs: []string{"klein-anime"}, Load: LoadOnDemand}))
			case reflect.TypeOf(SpeechConf{}):
				f.Set(reflect.ValueOf(SpeechConf{Enabled: true, ServerBin: "/opt/audiocpp_server", Port: 9197, GPUIDs: []int{2}, Voices: []SpeechVoiceConf{{Name: "me", File: "/v.wav"}}, Timeout: Duration{time.Minute}}))
			case reflect.TypeOf(PromptEnhancerConf{}):
				f.Set(reflect.ValueOf(PromptEnhancerConf{Enabled: true, Model: "unsloth/Qwen3-4B-GGUF:Q4_K_M", Port: 9198, GPUIDs: []int{4}, ContextLength: 8192, ExtraArgs: []string{"--no-mmproj"}, Timeout: Duration{time.Minute}}))
			case reflect.TypeOf(ChatConf{}):
				temp, topK := 0.5, 20
				f.Set(reflect.ValueOf(ChatConf{SystemPrompt: "Be kind.", Temperature: &temp, TopK: &topK, MaxTokens: 100, Voice: "tts|me", VoiceLang: "en"}))
			case reflect.TypeOf(PublicAPIConf{}):
				f.Set(reflect.ValueOf(PublicAPIConf{TailscaleFunnel: true, TailscaleBin: "/usr/bin/tailscale", HTTPSPort: 8443, MaxConcurrent: 3}))
			case reflect.TypeOf(OnDemandConf{}):
				f.Set(reflect.ValueOf(OnDemandConf{Enabled: true, IdleUnload: Duration{time.Hour}, LoadTimeout: Duration{time.Minute}, KeepMin: Duration{2 * time.Minute}, MaxWaiting: 9,
					WarmEvictAfter: Duration{time.Minute}, BatchWindow: Duration{time.Second}, PreloadAfter: Duration{3 * time.Minute}}))
			case reflect.TypeOf(RAMCacheConf{}):
				f.Set(reflect.ValueOf(RAMCacheConf{Enabled: true, BudgetGB: 64, ReserveGB: 8, Lock: true}))
			case reflect.TypeOf(UpdatesConf{}):
				off := false
				f.Set(reflect.ValueOf(UpdatesConf{Check: &off}))
			case reflect.TypeOf(BackupConf{}):
				off := false
				f.Set(reflect.ValueOf(BackupConf{Enabled: true, Dir: "/srv/backups", Keep: 3, Time: "02:30", DocsIndex: &off}))
			case reflect.TypeOf(DocsConf{}):
				users := false
				gpu := 3
				f.Set(reflect.ValueOf(DocsConf{Enabled: true, MaxProjectMB: 512, MaxUserMB: 4096, Users: &users, Embedder: "harrier-0.6b", Reranker: "gte-reranker-modernbert-base",
					GPU: &gpu, EmbedderPort: 9330, RerankerPort: 9331, EmbedderArgs: []string{"-fa", "off"}, RerankerArgs: []string{"--threads", "2"}, RerankTop: 20, RerankSeconds: 15}))
			case reflect.TypeOf(MCPConf{}):
				f.Set(reflect.ValueOf(MCPConf{Servers: map[string]MCPServerConf{"fs": {Command: "/usr/bin/mcp-fs", Args: []string{"/srv"}, Env: map[string]string{"T": "${T}"}, Timeout: Duration{time.Minute}, Tools: []string{"read"}, Approve: McpApproveReadonly, Users: true}},
					MCPServers: map[string]MCPServerConf{"gh": {URL: "https://example.com/mcp", Headers: map[string]string{"Authorization": "Bearer ${PAT}"}}}}))
			default:
				f.Field(0).SetInt(int64(time.Second))
			}
		default:
			t.Fatalf("field %s: kind %s not covered by this test", v.Type().Field(i).Name, f.Kind())
		}
	}
	dst := &Config{Path: "/keep"}
	dst.ApplyLocked(src)
	dv := reflect.ValueOf(dst).Elem()
	for i := 0; i < v.NumField(); i++ {
		if isConfigKey(v.Type().Field(i)) && !reflect.DeepEqual(dv.Field(i).Interface(), v.Field(i).Interface()) {
			t.Errorf("field %s not copied", v.Type().Field(i).Name)
		}
	}
	if dst.Path != "/keep" {
		t.Error("applyLocked overwrote the config path")
	}
}

// isConfigKey: a field the file can set. Mu and Path are exported for the
// other packages, not for the file (yaml:"-").
func isConfigKey(f reflect.StructField) bool {
	return f.IsExported() && f.Tag.Get("yaml") != "-"
}
