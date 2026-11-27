package speechtext

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func TestSpeechText(t *testing.T) {
	in := "<think>plan it</think># Setup\n\nRun this:\n\n```bash\ngo build\n```\n\n" +
		"- **First**, install [Go](https://go.dev).\n- Then see https://example.com/x for `make` details\n\n" +
		"| Model | Size |\n|---|---|\n| Ming | 1.7 GB |\n\n> Note: it's *fast*.\n\nA line that wraps\nonto the next one.\n\n---\n![pic](a.png)"
	want := "Setup.\nRun this:\nFirst, install Go.\nThen see for make details.\nModel, Size.\nMing, 1.7 GB.\nNote: it's fast.\nA line that wraps onto the next one."
	if got := SpeechText(in); got != want {
		t.Errorf("speechText:\n got %q\nwant %q", got, want)
	}
	if got := SpeechText("```\nonly code\n```"); got != "" {
		t.Errorf("a reply of code only: %q", got)
	}
	if got := SpeechText("Answer.<think>never closed"); got != "Answer." {
		t.Errorf("unclosed reasoning: %q", got)
	}
}

func TestSpeechTextMath(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{`Area is $\pi r^2$.`, "Area is pi r squared."},
		{`So $\frac{a}{b} = c$ here.`, "So a over b equals c here."},
		{`Take $\sqrt{x}$ and $a \times b$.`, "Take the square root of x and a times b."},
		{`Need $x \le 5$ or $y \geq 2$.`, "Need x is less than or equal to 5 or y is greater than or equal to 2."},
		{`With $\alpha + \beta$, $x_1$ and $e^{-1}$.`, "With alpha plus beta, x sub 1 and e to the power of minus 1."},
		{`Inline \(x^3\) too.`, "Inline x cubed too."},
		{`Half: $\frac{\sqrt{2}}{2}$.`, "Half: the square root of 2 over 2."},
		{`Hard: $\int_0^1 f(x)\,dx$.`, "Hard: (formula)."},
		{"The energy:\n$$\nE = mc^2\n$$\nwhere m is mass.", "The energy:\n(formula) where m is mass."},
		{"Also \\[ \\sum_{i=1}^n i \\] holds.", "Also (formula) holds."},
		// prices stay as they are
		{"It costs $5 and $10.", "It costs $5 and $10."},
		{"From $100-$200 a month, or US$5.", "From $100-$200 a month, or US$5."},
		{"I have $a and $b left.", "I have $a and $b left."},
		// code is never read as math
		{"Run `echo $HOME$` now.", "Run echo $HOME$ now."},
		{"```mermaid\ngraph TD; A-->B\n```\nDone.", "Done."},
		{"```bash\necho $x$\n```\nOk $y$.", "Ok y."},
		// an unclosed delimiter stays as written
		{"Start $$ x", "Start $$ x"},
	} {
		if got := SpeechText(tc.in); got != tc.want {
			t.Errorf("speechText(%q)\n got %q\nwant %q", tc.in, got, tc.want)
		}
	}
}

func TestDetectLang(t *testing.T) {
	for text, want := range map[string]string{
		"The model is loaded and the reply is ready for you.":              "en",
		"Модель загружена, и ответ готов.":                                 "ru",
		"Die Antwort ist fertig und das Modell ist nicht langsam.":         "de",
		"La réponse est prête et le modèle est rapide pour vous.":          "fr",
		"La respuesta está lista y el modelo es rápido para los usuarios.": "es",
		"模型已经加载，回答准备好了。":                                                   "zh",
		"モデルは読み込まれました。":                                                    "ja",
		"모델이 로드되었습니다.":                                                     "ko",
		"OK":                                                               "en",
	} {
		if got := DetectLang(text); got != want {
			t.Errorf("detectLang(%q) = %s, want %s", text, got, want)
		}
	}
}

func TestJoinWAVs(t *testing.T) {
	a, b := monoWAV(24000, 1, 3), monoWAV(24000, 2, 5)
	out, err := JoinWAVs([][]byte{a, b})
	if err != nil {
		t.Fatal(err)
	}
	fc, data, err := WavChunks(out)
	if err != nil || len(fc) != 16 || len(data) != 16 {
		t.Fatalf("joined: fmt %d bytes, data %d bytes, %v", len(fc), len(data), err)
	}
	if got := binary.LittleEndian.Uint32(out[4:8]); int(got) != len(out)-8 {
		t.Errorf("RIFF size %d for a %d byte file", got, len(out))
	}
	if data[0] != 1 || data[6] != 2 {
		t.Errorf("samples out of order: %v", data)
	}
	if _, err := JoinWAVs([][]byte{a, monoWAV(44100, 1, 3)}); err == nil {
		t.Error("joined WAVs with different sample rates")
	}
	streamed := append([]byte(nil), a...)
	binary.LittleEndian.PutUint32(streamed[40:44], 0xFFFFFFFF)
	if _, data, err := WavChunks(streamed); err != nil || len(data) != 6 {
		t.Errorf("a streamed WAV's data: %d bytes, %v", len(data), err)
	}
	if IsWAV([]byte("RIFF....AVI ")) {
		t.Error("an AVI counted as WAV")
	}
}

// monoWAV is a mono 16-bit WAV of n samples, all v.
func monoWAV(rate int, v int16, n int) []byte {
	var b bytes.Buffer
	le := binary.LittleEndian
	b.WriteString("RIFF")
	binary.Write(&b, le, uint32(36+2*n))
	b.WriteString("WAVEfmt ")
	binary.Write(&b, le, uint32(16))
	binary.Write(&b, le, uint16(1))
	binary.Write(&b, le, uint16(1))
	binary.Write(&b, le, uint32(rate))
	binary.Write(&b, le, uint32(rate*2))
	binary.Write(&b, le, uint16(2))
	binary.Write(&b, le, uint16(16))
	b.WriteString("data")
	binary.Write(&b, le, uint32(2*n))
	for i := 0; i < n; i++ {
		binary.Write(&b, le, v)
	}
	return b.Bytes()
}
