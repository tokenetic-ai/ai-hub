package config

import (
	"strings"
	"testing"
)

// TestReaderDefaultIsTheStockModel: the image reader (and the prompt
// enhancer, which uses it) defaults to the stock Qwen3.5-4B. The Heretic
// one, with its refusals removed, is there only for whoever picks it, and
// Settings says what it is; a config that names it keeps it.
func TestReaderDefaultIsTheStockModel(t *testing.T) {
	if m := (ImageRecConf{}).ModelOrDefault(); m != "unsloth/Qwen3.5-4B-GGUF:Q4_K_M" {
		t.Errorf("default: %q", m)
	}
	cfg, err := decodeAndValidate(validBase + "image_recognition: {enabled: true, model: qwen3.5-4b-heretic}\n")
	if err != nil || cfg.ImageRecognition.ModelOrDefault() != "darrellbest/Qwen3.5-4B-Heretic-GGUF:Q4_K_M" {
		t.Errorf("a config that names heretic: %v %q", err, cfg.ImageRecognition.ModelOrDefault())
	}
	labels := map[string]string{}
	for _, p := range SectionPresets()["image_reader"] {
		labels[p.Name] = p.Label
	}
	if !strings.Contains(labels["qwen3.5-4b-heretic"], "no refusals") || strings.Contains(labels["qwen3.5-4b"], "refusals") || len(labels) != 3 {
		t.Errorf("labels: %v", labels)
	}
}
