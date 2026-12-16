package proxy

import "testing"

func TestRequestIsStreaming(t *testing.T) {
	if requestIsStreaming([]byte(`{"stream":true,"model":"m"}`)) != true {
		t.Fatalf("stream:true not detected")
	}
	if requestIsStreaming([]byte(`{"stream":false,"model":"m"}`)) != false {
		t.Fatalf("stream:false misdetected")
	}
	if requestIsStreaming([]byte(`{"model":"m"}`)) != false {
		t.Fatalf("absent stream misdetected")
	}
	if requestIsStreaming([]byte(`not json`)) != false {
		t.Fatalf("non-JSON body misdetected")
	}
}
