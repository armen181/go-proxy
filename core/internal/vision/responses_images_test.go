package vision

import (
	"strings"
	"testing"
)

// P11: Responses-native clients send images as input[].content[] parts of
// type input_image. The bridge must see them, or a text-only model gets the
// raw image.
func TestHasImageRecognizesResponsesInputImage(t *testing.T) {
	body := []byte(`{"model":"m","input":[{"role":"user","content":[
		{"type":"input_text","text":"look"},
		{"type":"input_image","image_url":"data:image/png;base64,AAAA"}]}]}`)
	if got := hasImage(body); got != 1 {
		t.Fatalf("responses input_image: got %d, want 1", got)
	}
}

func TestStripImagesHandlesResponsesInput(t *testing.T) {
	body := []byte(`{"model":"m","input":[{"role":"user","content":[
		{"type":"input_image","image_url":"data:image/png;base64,AAAA"}]}]}`)
	out, err := stripImages(body, "text-only")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "input_image") || strings.Contains(string(out), "AAAA") {
		t.Fatalf("image survived strip: %s", out)
	}
	if !strings.Contains(string(out), "could not be read: text-only") {
		t.Fatalf("placeholder missing: %s", out)
	}
	if !strings.Contains(string(out), `"input":[`) {
		t.Fatalf("input array lost: %s", out)
	}
}
