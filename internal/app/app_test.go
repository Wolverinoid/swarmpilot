package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCheck(t *testing.T) {
	ok := httptest.NewServer(Handler())
	defer ok.Close()
	if err := Check(context.Background(), strings.TrimPrefix(ok.URL, "http://")); err != nil {
		t.Fatal(err)
	}

	bad := httptest.NewServer(http.NotFoundHandler())
	defer bad.Close()
	if err := Check(context.Background(), strings.TrimPrefix(bad.URL, "http://")); err == nil {
		t.Fatal("want error on non-200")
	}
}
