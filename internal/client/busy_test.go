package client

import (
	"fmt"
	"net/http"
	"testing"
)

// A busy refusal is told by its code and retryable flag together; the
// port-kill route's own code "busy" carries no flag and is not one.
func TestIsBusyParsesTheReply(t *testing.T) {
	for _, c := range []struct {
		body string
		want bool
	}{
		{`{"error":"busy, try again in a moment","code":"busy","retryable":true}`, true},
		{`{"error":"port 3000 is held by node","code":"busy"}`, false},
		{`{"error":"unknown server \"web\""}`, false},
	} {
		err := decodeReply(&http.Response{StatusCode: http.StatusConflict}, []byte(c.body), http.MethodPost, "/api/servers/web/start", nil)
		if got := IsBusy(err); got != c.want {
			t.Errorf("%s: IsBusy = %v, want %v", c.body, got, c.want)
		}
		if c.want && err.Error() != "busy, try again in a moment" {
			t.Errorf("busy reply shows %q, want the daemon's text", err)
		}
		if got := IsBusy(fmt.Errorf("start web: %w", err)); got != c.want {
			t.Errorf("%s wrapped: IsBusy = %v, want %v", c.body, got, c.want)
		}
	}
}
