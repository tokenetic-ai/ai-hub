package config

import (
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strings"
)

// Extra arguments go to llama-server, sd-server and audiocpp_server as they
// are. Some of those programs' flags would let whoever sets them take over
// the machine: run commands, read or write any file the service can, serve a
// folder on the network, download files or connect to other machines. They
// are refused wherever extra arguments are set, so a stolen admin session
// can't use them, and any change to extra arguments needs the admin's
// password again (whyArgs).

const (
	whyCommands = "it lets the model run commands on this machine"
	whyFiles    = "it lets the model program read or write files on this machine"
	whyNetwork  = "it makes the model program download files or connect to other machines"
	// whyArgs is why a change to extra arguments needs the password.
	whyArgs = "it changes the extra arguments AI Hub starts the models with"
)

// blockedArgs are the refused flags, every spelling, with why. Flags a build
// doesn't have are harmless to list. llama-server's are from b12359;
// sd-server's are the last four.
var blockedArgs = func() map[string]string {
	m := map[string]string{}
	add := func(why string, flags ...string) {
		for _, f := range flags {
			m[f] = why
		}
	}
	add(whyCommands,
		"--tools", "--tools-runtime", "-ag", "--agent", "--allow-unauthenticated-tools",
		"--mcp-servers-config", "--mcp-servers-json",
		"--video-ffmpeg-dir") // runs the ffmpeg it finds in that folder
	add(whyFiles,
		"--path", "--log-file", "--log-prompts-dir", "--slot-save-path",
		"--ssl-key-file", "--ssl-cert-file", "--api-key-file",
		"--media-path", "--models-dir", "--models-preset",
		"--chat-template-file", "--grammar-file", "-jf", "--json-schema-file",
		"--ui-config-file", "--webui-config-file",
		"-lcs", "--lookup-cache-static", "-lcd", "--lookup-cache-dynamic",
		"--serve-html-path", "-o", "--output", "--preview-path")
	add(whyNetwork,
		"-hf", "-hfr", "--hf-repo", "-hfd", "-hfrd", "--hf-repo-draft", "--spec-draft-hf",
		"-hfv", "-hfrv", "--hf-repo-v", "-hffv", "--hf-file-v", // older builds' vocoder
		"-dr", "--docker-repo", "--rpc", "--connect", "--connect-code",
		"--ui-mcp-proxy", "--webui-mcp-proxy", "--media-allow-private-urls",
		// llama-server's built-in models, fetched from the internet
		"--embd-gemma-default", "--fim-qwen-1.5b-default", "--fim-qwen-3b-default",
		"--fim-qwen-7b-default", "--fim-qwen-7b-spec", "--fim-qwen-14b-spec", "--fim-qwen-30b-default",
		"--gpt-oss-20b-default", "--gpt-oss-120b-default",
		"--vision-gemma-4b-default", "--vision-gemma-12b-default")
	return m
}()

// hfURLArgs download one file from an address. Only Hugging Face is allowed,
// where AI Hub gets models anyway: pinning a vision model's projector file
// is done this way (docs/guide/chat.md).
var hfURLArgs = map[string]bool{"-mu": true, "--model-url": true, "-mmu": true, "--mmproj-url": true}

func huggingFaceURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && u.Scheme == "https" && u.Host == "huggingface.co" && u.User == nil
}

// CheckExtraArgs refuses a blocked flag in args, alone or as --flag=value.
// where names the setting in the error ("extra_args", "instance a
// extra_args").
func CheckExtraArgs(where string, args []string) error {
	for i, a := range args {
		flag, val, inline := strings.Cut(a, "=")
		if hfURLArgs[flag] {
			if !inline && i+1 < len(args) {
				val = args[i+1]
			}
			if !huggingFaceURL(val) {
				return fmt.Errorf("%s in %s must be a https://huggingface.co/ address: elsewhere %s", flag, where, whyNetwork)
			}
			continue
		}
		if why, ok := blockedArgs[flag]; ok {
			return fmt.Errorf("%s isn't allowed in %s: %s", flag, where, why)
		}
	}
	return nil
}

// addonArgs are the extra arguments the add-on sections give their programs,
// by setting. Instances and the global extra_args are checked on their own.
func (cfg *Config) addonArgs() map[string][]string {
	out := map[string][]string{}
	for _, m := range []map[string][]string{cfg.ImageRecognition.args(), cfg.PromptEnhancer.args(),
		cfg.ImageGeneration.args(), cfg.TextToSpeech.args(), cfg.Docs.args()} {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}

func (c ImageRecConf) args() map[string][]string {
	return map[string][]string{"image_recognition.extra_args": c.ExtraArgs}
}

func (c PromptEnhancerConf) args() map[string][]string {
	return map[string][]string{"prompt_enhancer.extra_args": c.ExtraArgs}
}

func (c DocsConf) args() map[string][]string {
	return map[string][]string{"docs.embedder_args": c.EmbedderArgs, "docs.reranker_args": c.RerankerArgs}
}

func (c ImageGenConf) args() map[string][]string {
	out := map[string][]string{"image_generation.extra_args": c.ExtraArgs}
	for i, m := range c.Models {
		out[fmt.Sprintf("image_generation.models[%d].extra_args", i)] = m.ExtraArgs
	}
	return out
}

func (c SpeechConf) args() map[string][]string {
	out := map[string][]string{"text_to_speech.extra_args": c.ExtraArgs}
	for i, m := range c.Models {
		out[fmt.Sprintf("text_to_speech.models[%d].extra_args", i)] = m.ExtraArgs
	}
	return out
}

// checkArgs refuses blocked flags in the global and the add-ons' extra
// arguments, in a fixed order. ValidateInstance checks the instances'.
func (cfg *Config) checkArgs() []error {
	var errs []error
	if err := CheckExtraArgs("extra_args", cfg.ExtraArgs); err != nil {
		errs = append(errs, err)
	}
	addon := cfg.addonArgs()
	keys := make([]string, 0, len(addon))
	for k := range addon {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if err := CheckExtraArgs(k, addon[k]); err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

// argsChange is whyArgs when c sets other extra arguments than old anywhere
// (unset and empty are the same), "" otherwise.
func argsChange(old, c map[string][]string) string {
	for k, v := range c {
		if !slices.Equal(old[k], v) {
			return whyArgs
		}
	}
	for k, v := range old {
		if _, ok := c[k]; !ok && len(v) > 0 {
			return whyArgs
		}
	}
	return ""
}

// InstanceArgsChanged is true when an instance's extra_args go from old to
// n: nil follows the global extra_args, [] is none, so they differ. A new
// instance's old is nil.
func InstanceArgsChanged(old, n *[]string) bool {
	if (old == nil) != (n == nil) {
		return true
	}
	return old != nil && !slices.Equal(*old, *n)
}

// instanceArgsChanges lists why importing n changes the global or an
// instance's extra arguments: the sections cover the add-ons'.
func instanceArgsChanges(old, n *Config) []string {
	var out []string
	if !slices.Equal(old.ExtraArgs, n.ExtraArgs) {
		out = append(out, "extra_args: "+whyArgs)
	}
	for _, ic := range n.Instances {
		prev, _ := findInstance(old.Instances, ic.Name)
		if InstanceArgsChanged(prev.ExtraArgs, ic.ExtraArgs) {
			out = append(out, "instance "+ic.Name+": "+whyArgs)
		}
	}
	return out
}

func findInstance(list []InstanceConf, name string) (InstanceConf, bool) {
	for _, ic := range list {
		if ic.Name == name {
			return ic, true
		}
	}
	return InstanceConf{}, false
}

// firstReason is the first non-empty reason.
func firstReason(reasons ...string) string {
	for _, r := range reasons {
		if r != "" {
			return r
		}
	}
	return ""
}
