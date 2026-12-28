/*
Copyright The Kubernetes Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    https://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHealthz(t *testing.T) {
	var dra, nri error
	handler := healthz(map[string]func() error{
		"dra": func() error { return dra },
		"nri": func() error { return nri },
	})
	failing := errors.New("not connected")
	for _, tc := range []struct {
		target   string
		dra, nri error
		want     int
	}{
		{"/healthz", nil, nil, http.StatusOK},
		{"/healthz", nil, failing, http.StatusServiceUnavailable},
		{"/healthz?exclude=dra", failing, nil, http.StatusOK},
		{"/healthz?exclude=dra", failing, failing, http.StatusServiceUnavailable},
		{"/healthz?exclude=dra&exclude=nri", failing, failing, http.StatusOK},
	} {
		dra, nri = tc.dra, tc.nri
		w := httptest.NewRecorder()
		handler(w, httptest.NewRequest(http.MethodGet, tc.target, nil))
		if w.Code != tc.want {
			t.Errorf("GET %s with DRA at %v and NRI at %v = %d, want %d", tc.target, tc.dra, tc.nri, w.Code, tc.want)
		}
	}
}
