package notify

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/momaek/tolato/server/internal/model"
)

// Delivery errors end up in the log and on the settings page.
func TestDeliveryErrorsCarryNoCredentials(t *testing.T) {
	echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/token") {
			_, _ = w.Write([]byte(`{"errmsg":"ok","access_token":"hunter2-issued"}`))
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("no such bot: " + r.URL.Path))
	}))
	defer echo.Close()
	dead := httptest.NewServer(nil)
	dead.Close()

	d := New(nil)
	send := func(url string, cfg model.NotifySettings, source string) string {
		t.Helper()
		ch := model.NotifyChannel{Name: "c", TokenSource: source, Params: map[string]string{"bot_token": "hunter2-bot"}, Webhook: &model.NotifyWebhookSpec{Method: "POST", URL: url}}
		err := d.sendChannel(context.Background(), cfg, ch, Event{Type: EventOffline})
		if err == nil {
			t.Fatal("delivery unexpectedly succeeded")
		}
		if strings.Contains(err.Error(), "hunter2") {
			t.Errorf("credential in error: %v", err)
		}
		return err.Error()
	}
	source := func(url, path string) model.NotifySettings {
		return model.NotifySettings{TokenSources: []model.NotifyTokenSource{{
			Name: "s", Params: map[string]string{"corpsecret": "hunter2-corp"},
			Request: model.NotifyHTTPRequest{Method: "GET", URL: url + "/token?corpsecret={{corpsecret}}"},
			Extract: model.NotifyTokenExtract{TokenPath: path},
		}}}
	}

	send(dead.URL+"/bot{{bot_token}}/send", model.NotifySettings{}, "")
	if got := send(echo.URL+"/bot{{bot_token}}/send", model.NotifySettings{}, ""); !strings.Contains(got, "no such bot") {
		t.Errorf("response lost: %s", got)
	}
	send(echo.URL, source(dead.URL, "access_token"), "s")
	if got := send(echo.URL, source(echo.URL, "wrong.path"), "s"); !strings.Contains(got, "errmsg") {
		t.Errorf("response lost: %s", got)
	}
	send(echo.URL+"/x/{{token}}", source(echo.URL, "access_token"), "s")
}
