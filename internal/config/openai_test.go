package config

import (
	"slices"
	"testing"
)

func TestConfigChecksAPIKeysAndOrigins(t *testing.T) {
	for name, y := range map[string]string{
		"bad key":    "server_bin: /bin/true\napi_keys: ['a b']\n",
		"bad origin": "server_bin: /bin/true\ncors_origins: ['app.lan']\n",
		"path":       "server_bin: /bin/true\ncors_origins: ['http://app.lan/x']\n",
		"bad model":  "server_bin: /bin/true\ndefault_model: 'a/b'\n",
	} {
		cfg, err := DecodeConfig([]byte(y))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	cfg, _ := DecodeConfig([]byte("server_bin: /bin/true\ncors_origins: ['HTTP://App.Lan:3000/', '*']\napi_keys: [' k1 ', k1]\n"))
	if err := cfg.Validate(); err != nil || !slices.Equal(cfg.CORSOrigins, []string{"http://app.lan:3000", "*"}) || !slices.Equal(keyStrings(cfg.APIKeys), []string{"k1"}) {
		t.Errorf("normalized: %v %v %v", err, cfg.CORSOrigins, cfg.APIKeys)
	}
}
