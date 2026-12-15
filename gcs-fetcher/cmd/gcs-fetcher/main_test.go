/*
Copyright 2026 Google, Inc. All rights reserved.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"cloud.google.com/go/storage"
	"google.golang.org/api/option"
)

func TestRealGCSNewReaderGeneration(t *testing.T) {
	testCases := []struct {
		name           string
		generation     int64
		wantGeneration string
	}{
		{name: "without_generation", generation: 0, wantGeneration: ""},
		{name: "with_generation", generation: 1784180972427870, wantGeneration: "1784180972427870"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			var gotGeneration string
			var hasGeneration bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotGeneration = r.URL.Query().Get("generation")
				hasGeneration = r.URL.Query().Has("generation")
				if _, err := w.Write([]byte("content")); err != nil {
					t.Errorf("writing response failed: %v", err)
				}
			}))
			defer srv.Close()

			ctx := context.Background()
			client, err := storage.NewClient(ctx, option.WithoutAuthentication(), option.WithEndpoint(srv.URL+"/storage/v1/"))
			if err != nil {
				t.Fatalf("storage.NewClient() failed: %v", err)
			}
			defer client.Close()

			r, err := realGCS{client: client}.NewReader(ctx, "my-bucket", "src.zip", tc.generation)
			if err != nil {
				t.Fatalf("NewReader(generation=%d) failed: %v", tc.generation, err)
			}
			if _, err := io.ReadAll(r); err != nil {
				t.Fatalf("NewReader(generation=%d): reading object failed: %v", tc.generation, err)
			}
			if err := r.Close(); err != nil {
				t.Errorf("NewReader(generation=%d): closing reader failed: %v", tc.generation, err)
			}

			if hasGeneration != (tc.wantGeneration != "") || gotGeneration != tc.wantGeneration {
				t.Errorf("NewReader(generation=%d) requested generation %q (present: %t), want %q", tc.generation, gotGeneration, hasGeneration, tc.wantGeneration)
			}
		})
	}
}
