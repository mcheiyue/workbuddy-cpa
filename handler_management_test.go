package main

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestManagementRegisterReturnsRoutesAndResources(t *testing.T) {
	// Given: the management.register method.
	raw, err := handleMethod(pluginabi.MethodManagementRegister, nil)
	if err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatal(err)
	}
	if !envelope.OK {
		t.Fatalf("envelope=%s", raw)
	}
	var result struct {
		Routes    []struct{ Method, Path string } `json:"routes"`
		Resources []struct {
			Path        string `json:"path"`
			Menu        string `json:"menu"`
			Description string `json:"description"`
		} `json:"resources"`
	}
	if err := json.Unmarshal(envelope.Result, &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Routes) != 11 {
		t.Fatalf("routes count=%d, want 11", len(result.Routes))
	}
	completion := false
	for _, route := range result.Routes {
		if route.Path == "/workbuddy/login-complete" && route.Method == http.MethodPost {
			completion = true
		}
		if route.Method != http.MethodGet && route.Method != http.MethodPost {
			t.Fatalf("route method=%q, want GET or POST", route.Method)
		}
		if len(route.Path) == 0 {
			t.Fatal("route path is empty")
		}
	}
	if !completion {
		t.Fatal("missing saved-login confirmation route")
	}
	registered := make(map[string]struct{}, len(result.Resources))
	menuCount := 0
	for _, resource := range result.Resources {
		if resource.Path == "" {
			t.Fatal("resource path is empty")
		}
		if _, exists := registered[resource.Path]; exists {
			t.Fatalf("duplicate resource path=%q", resource.Path)
		}
		registered[resource.Path] = struct{}{}
		if resource.Menu != "" {
			menuCount++
		}
	}
	if len(result.Resources) != len(workbuddyWebAssets) {
		t.Fatalf("resources count=%d, want %d embedded resources", len(result.Resources), len(workbuddyWebAssets))
	}
	if _, ok := registered["/index.html"]; !ok {
		t.Fatal("resources missing /index.html")
	}
	if menuCount != 1 {
		t.Fatalf("menu resources=%d, want 1", menuCount)
	}
	for name := range workbuddyWebAssets {
		resourcePath := webResourcePrefix + name
		if name == "index.html" {
			resourcePath = "/index.html"
		}
		if _, ok := registered[resourcePath]; !ok {
			t.Fatalf("resources missing %q", resourcePath)
		}
	}
}

func TestManagementHandleUnknownRouteReturns404(t *testing.T) {
	// Given: management.handle with unknown path.
	rawRequest, err := json.Marshal(pluginapi.ManagementRequest{
		Method: "GET",
		Path:   "/workbuddy/unknown",
	})
	if err != nil {
		t.Fatal(err)
	}
	rawResponse, err := handleMethod(pluginabi.MethodManagementHandle, rawRequest)
	if err != nil {
		t.Fatal(err)
	}

	// Then: 404 envelope.
	var env struct {
		OK    bool `json:"ok"`
		Error *struct {
			Code       string `json:"code"`
			HTTPStatus int    `json:"http_status"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rawResponse, &env); err != nil {
		t.Fatal(err)
	}
	if env.OK {
		t.Fatal("expected ok=false for unknown management route")
	}
	if env.Error == nil || env.Error.Code != "not_found" {
		t.Fatalf("expected not_found error, got: %v", env.Error)
	}
	if env.Error.HTTPStatus != 404 {
		t.Fatalf("http_status=%d, want 404", env.Error.HTTPStatus)
	}
}

func TestManagementHandleInvalidJSONReturns400(t *testing.T) {
	// Given: malformed JSON body.
	// When: management.handle processes it.
	rawResponse, err := handleMethod(pluginabi.MethodManagementHandle, []byte("{invalid"))
	if err != nil {
		t.Fatal(err)
	}

	// Then: 400 envelope.
	var env struct {
		OK    bool `json:"ok"`
		Error *struct {
			Code       string `json:"code"`
			HTTPStatus int    `json:"http_status"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rawResponse, &env); err != nil {
		t.Fatal(err)
	}
	if env.OK {
		t.Fatal("expected ok=false for invalid JSON")
	}
	if env.Error == nil || env.Error.Code != "invalid_request" {
		t.Fatalf("expected invalid_request error, got: %v", env.Error)
	}
	if env.Error.HTTPStatus != 400 {
		t.Fatalf("http_status=%d, want 400", env.Error.HTTPStatus)
	}
}
