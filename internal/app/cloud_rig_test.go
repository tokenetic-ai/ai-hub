package app

import (
	"fmt"
	"net"
	"net/http"
	"os"

	"github.com/tokenetic-ai/ai-hub/internal/fakes"
)

// fakeCloudEnv serves a fake cloud in the tools rig (see toolsRigEnv), to
// check the cloud UI by hand: AI_HUB_FAKE_CLOUD=127.0.0.1:8195, with
// `cloud: {base_url: http://127.0.0.1:8195/v1}` in the rig's config. Its
// key is fakes.FakeCloudKey; a message with "cloud-402", "cloud-cut"… gets
// that error (fakes.FakeCloud).
const fakeCloudEnv = "AI_HUB_FAKE_CLOUD"

func init() {
	addr := os.Getenv(fakeCloudEnv)
	if addr == "" || os.Getenv(toolsRigEnv) == "" || os.Getenv(fakes.FakeServerEnv) == "1" {
		return
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake cloud:", err)
		os.Exit(1)
	}
	go http.Serve(ln, &fakes.FakeCloud{In: 1200, Out: 300})
	fmt.Fprintln(os.Stderr, "fake cloud at http://"+addr+"/v1, key "+fakes.FakeCloudKey)
}
