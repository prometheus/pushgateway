// Copyright The Prometheus Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package v1

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/promslog"
	"github.com/prometheus/common/route"
	"google.golang.org/protobuf/proto"

	"github.com/prometheus/pushgateway/storage"
	"github.com/prometheus/pushgateway/testutil"
)

var (
	logger    = promslog.NewNopLogger()
	testFlags = map[string]string{
		"flag1": "value1",
		"flag2": "value2",
		"flag3": "value3",
	}
	testBuildInfo = map[string]string{
		"build1": "value1",
		"build2": "value2",
		"build3": "value3",
	}

	mf1 = &dto.MetricFamily{
		Name: new("mf1"),
		Type: dto.MetricType_SUMMARY.Enum(),
		Metric: []*dto.Metric{
			{
				Label: []*dto.LabelPair{
					{
						Name:  new("instance"),
						Value: new(`inst'a"n\ce1`),
					},
					{
						Name:  new("job"),
						Value: new("Björn"),
					},
				},
				Summary: &dto.Summary{
					SampleCount: proto.Uint64(0),
					SampleSum:   proto.Float64(0),
				},
			},
		},
	}
	mfh = &dto.MetricFamily{
		Name: new("mfh"),
		Type: dto.MetricType_HISTOGRAM.Enum(),
		Metric: []*dto.Metric{
			{
				Label: []*dto.LabelPair{
					{
						Name:  new("testing"),
						Value: new("int classic histogram"),
					},
				},
				Histogram: &dto.Histogram{
					SampleCount: proto.Uint64(20),
					SampleSum:   new(99.23),
					Bucket: []*dto.Bucket{
						{
							UpperBound:      proto.Float64(250000),
							CumulativeCount: proto.Uint64(3),
						},
						{
							UpperBound:      proto.Float64(500000),
							CumulativeCount: proto.Uint64(17),
						},
					},
				},
			},
			{
				Label: []*dto.LabelPair{
					{
						Name:  new("testing"),
						Value: new("float classic histogram"),
					},
				},
				Histogram: &dto.Histogram{
					SampleCountFloat: proto.Float64(20),
					SampleSum:        new(99.23),
					Bucket: []*dto.Bucket{
						{
							UpperBound:           proto.Float64(250000),
							CumulativeCountFloat: proto.Float64(3),
						},
						{
							UpperBound:           proto.Float64(500000),
							CumulativeCountFloat: proto.Float64(17),
						},
					},
				},
			},
			{
				Label: []*dto.LabelPair{
					{
						Name:  new("testing"),
						Value: new("int native histogram"),
					},
				},
				Histogram: &dto.Histogram{
					SampleCount:   proto.Uint64(20),
					SampleSum:     new(99.23),
					Schema:        proto.Int32(1),
					NegativeDelta: []int64{0, 2, -2, 0},
					PositiveDelta: []int64{0, 2, -2, 0},
					PositiveSpan: []*dto.BucketSpan{
						{
							Offset: proto.Int32(0),
							Length: proto.Uint32(2),
						},
						{
							Offset: proto.Int32(0),
							Length: proto.Uint32(2),
						},
					},
					NegativeSpan: []*dto.BucketSpan{
						{
							Offset: proto.Int32(0),
							Length: proto.Uint32(2),
						},
						{
							Offset: proto.Int32(0),
							Length: proto.Uint32(2),
						},
					},
				},
			},
			{
				Label: []*dto.LabelPair{
					{
						Name:  new("testing"),
						Value: new("float native histogram"),
					},
				},
				Histogram: &dto.Histogram{
					SampleCountFloat: proto.Float64(20),
					SampleSum:        new(99.23),
					Schema:           proto.Int32(1),
					NegativeCount:    []float64{2, 2, -2, 0},
					PositiveCount:    []float64{2, 2, -2, 0},
					PositiveSpan: []*dto.BucketSpan{
						{
							Offset: proto.Int32(0),
							Length: proto.Uint32(2),
						},
						{
							Offset: proto.Int32(0),
							Length: proto.Uint32(2),
						},
					},
					NegativeSpan: []*dto.BucketSpan{
						{
							Offset: proto.Int32(0),
							Length: proto.Uint32(2),
						},
						{
							Offset: proto.Int32(0),
							Length: proto.Uint32(2),
						},
					},
				},
			},
		},
	}

	grouping1 = map[string]string{
		"job":      "Björn",
		"instance": `inst'a"n\ce1`,
	}
)

func convertMap(m map[string]string) map[string]any {
	result := map[string]any{}
	for k, v := range m {
		result[k] = v
	}
	return result
}

func TestQueryAPICORS(t *testing.T) {
	const (
		origin  = "https://dashboard.example.org"
		pattern = `https://dashboard\.example\.org|https://charts\.example\.org:8443`
	)
	dms := storage.NewDiskMetricStore("", time.Minute, nil, logger)
	t.Cleanup(func() {
		if err := dms.Shutdown(); err != nil {
			t.Error(err)
		}
	})

	for _, tc := range []struct {
		name, pattern, path, origin, preflight string
		allowed                                bool
	}{
		{"disabled", "", "/metrics", origin, "", false},
		{"disabled preflight", "", "/status", origin, "GET", false},
		{"no origin", ".*", "/metrics", "", "", false},
		{"allowed", pattern, "/metrics", origin, "", true},
		{"allowed with port", pattern, "/status", "https://charts.example.org:8443", "", true},
		{"partial match", pattern, "/metrics", origin + ".example.net", "", false},
		{"allowed preflight", pattern, "/status", origin, "GET", true},
		{"other origin", pattern, "/metrics", "https://other.example.org", "GET", false},
		{"unsupported method", pattern, "/metrics", origin, "DELETE", false},
		{"outside query API", pattern, "/admin/wipe", origin, "GET", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := New(logger, dms, testFlags, testBuildInfo)
			var err error
			api.CORSHandler, err = NewCORSHandler(tc.pattern)
			if err != nil {
				t.Fatal(err)
			}
			r := route.New()
			api.Register(r)

			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if tc.preflight != "" {
				req.Method = http.MethodOptions
				req.Header.Set("Access-Control-Request-Method", tc.preflight)
				req.Header.Set("Access-Control-Request-Headers", "authorization")
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if req.Method == http.MethodGet {
				if w.Code != http.StatusOK || !json.Valid(w.Body.Bytes()) {
					t.Fatalf("Unexpected query response: %d %s", w.Code, w.Body)
				}
				if got := w.Header().Get("Cache-Control"); got != "no-cache, no-store, must-revalidate" {
					t.Errorf("Unexpected query API cache policy: %q", got)
				}
			}
			if !tc.allowed {
				for name := range w.Header() {
					if strings.HasPrefix(name, "Access-Control-") {
						t.Errorf("Unexpected CORS header %s", name)
					}
				}
				return
			}
			if got := w.Header().Get("Access-Control-Allow-Origin"); got != tc.origin {
				t.Errorf("Allowed origin = %q, want %q", got, tc.origin)
			}
			if tc.preflight != "" && (w.Code/100 != 2 ||
				w.Header().Get("Access-Control-Allow-Methods") != http.MethodGet ||
				w.Header().Get("Access-Control-Allow-Headers") != "authorization") {
				t.Errorf("Unexpected preflight response: %d %v", w.Code, w.Header())
			}
		})
	}
}

func TestInvalidCORSOrigin(t *testing.T) {
	if _, err := NewCORSHandler("["); err == nil {
		t.Error("Expected invalid CORS origin regex to be rejected")
	}
}

func TestStatusAPI(t *testing.T) {
	dms := storage.NewDiskMetricStore("", 100*time.Millisecond, nil, logger)
	testAPI := New(logger, dms, testFlags, testBuildInfo)

	req, err := http.NewRequest("GET", "http://example.org/", &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}

	w := httptest.NewRecorder()

	testResponse := response{}
	testAPI.status(w, req)
	if err := json.Unmarshal(w.Body.Bytes(), &testResponse); err != nil {
		t.Fatalf("unexpected error unmarshaling response: %v", err)
	}
	jsonData := testResponse.Data.(map[string]any)
	responseFlagData := jsonData["flags"].(map[string]any)
	responseBuildInfo := jsonData["build_information"].(map[string]any)

	if expected, got := http.StatusOK, w.Code; expected != got {
		t.Errorf("Wanted status code %v, got %v.", expected, got)
	}

	if !reflect.DeepEqual(responseFlagData, convertMap(testFlags)) {
		t.Errorf("Wanted following flags %q, got %q.", testFlags, responseFlagData)
	}

	if !reflect.DeepEqual(responseBuildInfo, convertMap(testBuildInfo)) {
		t.Errorf("Wanted following build info %q, got %q.", testBuildInfo, responseBuildInfo)
	}
}

func TestMetricsAPI(t *testing.T) {
	dms := storage.NewDiskMetricStore("", 100*time.Millisecond, nil, logger)
	testAPI := New(logger, dms, testFlags, testBuildInfo)

	req, err := http.NewRequest("GET", "http://example.org/", &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}

	w := httptest.NewRecorder()

	testAPI.metrics(w, req)

	if expected, got := http.StatusOK, w.Code; expected != got {
		t.Errorf("Wanted status code %v, got %v.", expected, got)
	}

	requiredResponse := `{"status":"success","data":[]}`

	if expected, got := requiredResponse, w.Body.String(); expected != got {
		t.Errorf("Wanted response %q, got %q.", requiredResponse, w.Body.String())
	}

	testTime, _ := time.Parse(time.RFC3339Nano, "2020-03-10T00:54:08.025744841+05:30")

	errCh := make(chan error, 1)

	dms.SubmitWriteRequest(storage.WriteRequest{
		Labels:         grouping1,
		Timestamp:      testTime,
		MetricFamilies: testutil.MetricFamiliesMap(mf1, mfh),
		Done:           errCh,
	})

	for err := range errCh {
		t.Fatal("Unexpected error:", err)
	}

	w = httptest.NewRecorder()

	testAPI.metrics(w, req)

	var prettyJSON bytes.Buffer
	json.Indent(&prettyJSON, w.Body.Bytes(), "", "\t")

	requiredResponse = `{
	"status": "success",
	"data": [
		{
			"labels": {
				"instance": "inst'a\"n\\ce1",
				"job": "Björn"
			},
			"last_push_successful": true,
			"mf1": {
				"time_stamp": "2020-03-10T00:54:08.025744841+05:30",
				"type": "SUMMARY",
				"metrics": [
					{
						"count": "0",
						"labels": {
							"instance": "inst'a\"n\\ce1",
							"job": "Björn"
						},
						"quantiles": {},
						"sum": "0"
					}
				]
			},
			"mfh": {
				"time_stamp": "2020-03-10T00:54:08.025744841+05:30",
				"type": "HISTOGRAM",
				"metrics": [
					{
						"buckets": {
							"250000": "3",
							"500000": "17"
						},
						"count": "20",
						"labels": {
							"instance": "inst'a\"n\\ce1",
							"job": "Björn",
							"testing": "int classic histogram"
						},
						"sum": "99.23"
					},
					{
						"buckets": {
							"250000": "3",
							"500000": "17"
						},
						"count": "20",
						"labels": {
							"instance": "inst'a\"n\\ce1",
							"job": "Björn",
							"testing": "float classic histogram"
						},
						"sum": "99.23"
					},
					{
						"buckets": [
							[
								1,
								"-1.414213562373095",
								"-1",
								"2"
							],
							[
								0,
								"1",
								"1.414213562373095",
								"2"
							]
						],
						"count": "20",
						"labels": {
							"instance": "inst'a\"n\\ce1",
							"job": "Björn",
							"testing": "int native histogram"
						},
						"sum": "99.23"
					},
					{
						"buckets": [
							[
								1,
								"-2",
								"-1.414213562373095",
								"-2"
							],
							[
								1,
								"-1.414213562373095",
								"-1",
								"2"
							],
							[
								1,
								"-1",
								"-0.7071067811865475",
								"2"
							],
							[
								0,
								"0.7071067811865475",
								"1",
								"2"
							],
							[
								0,
								"1",
								"1.414213562373095",
								"2"
							],
							[
								0,
								"1.414213562373095",
								"2",
								"-2"
							]
						],
						"count": "20",
						"labels": {
							"instance": "inst'a\"n\\ce1",
							"job": "Björn",
							"testing": "float native histogram"
						},
						"sum": "99.23"
					}
				]
			},
			"push_failure_time_seconds": {
				"time_stamp": "2020-03-10T00:54:08.025744841+05:30",
				"type": "GAUGE",
				"help": "Last Unix time when changing this group in the Pushgateway failed.",
				"metrics": [
					{
						"labels": {
							"instance": "inst'a\"n\\ce1",
							"job": "Björn"
						},
						"value": "0"
					}
				]
			},
			"push_time_seconds": {
				"time_stamp": "2020-03-10T00:54:08.025744841+05:30",
				"type": "GAUGE",
				"help": "Last Unix time when changing this group in the Pushgateway succeeded.",
				"metrics": [
					{
						"labels": {
							"instance": "inst'a\"n\\ce1",
							"job": "Björn"
						},
						"value": "1.583781848025745e+09"
					}
				]
			}
		}
	]
}`

	if expected, got := http.StatusOK, w.Code; expected != got {
		t.Errorf("Wanted status code %v, got %v.", expected, got)
	}

	if expected, got := requiredResponse, prettyJSON.String(); expected != got {
		t.Errorf("Wanted response %q, got %q.", expected, got)
	}
}
