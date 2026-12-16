package reverse_exporter

import (
	"errors"
	"net/http"
	"testing"

	"github.com/julienschmidt/httprouter"
)

func TestAddRouteReportsConflicts(t *testing.T) {
	router := httprouter.New()
	if err := addRoute(router, "/a/:x", http.NotFoundHandler()); err != nil {
		t.Fatal(err)
	}
	if err := addRoute(router, "/a/b", http.NotFoundHandler()); !errors.Is(err, errRouteConflict) {
		t.Fatalf("got %v, want errRouteConflict", err)
	}
}
