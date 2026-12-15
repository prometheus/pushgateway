// Copyright 2020 The Prometheus Authors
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

// Package v1 defines the pushgateway API.
package v1

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/promslog"
	"github.com/prometheus/common/route"
	"github.com/rs/cors"

	"github.com/prometheus/pushgateway/handler"
	"github.com/prometheus/pushgateway/histogram"
	"github.com/prometheus/pushgateway/storage"
)

type status string

const (
	statusSuccess status = "success"
	statusError   status = "error"
)

type errorType string

const (
	errorNone        errorType = ""
	errorTimeout     errorType = "timeout"
	errorCanceled    errorType = "canceled"
	errorExec        errorType = "execution"
	errorBadData     errorType = "bad_data"
	errorInternal    errorType = "internal"
	errorUnavailable errorType = "unavailable"
	errorNotFound    errorType = "not_found"
)

type apiError struct {
	typ errorType
	err error
}

func (e *apiError) Error() string {
	return fmt.Sprintf("%s: %s", e.typ, e.err)
}

// NewCORSHandler allows query API reads from origins matching the fully
// anchored regular expression. An empty expression disables CORS.
func NewCORSHandler(origin string) (func(http.Handler) http.Handler, error) {
	if origin == "" {
		return nil, nil
	}
	re, err := regexp.Compile("^(?:" + origin + ")$")
	if err != nil {
		return nil, err
	}
	return cors.New(cors.Options{
		AllowOriginFunc: re.MatchString,
		AllowedMethods:  []string{http.MethodGet},
		AllowedHeaders:  []string{"Accept", "Authorization", "Content-Type", "Origin"},
		ExposedHeaders:  []string{"Date"},
	}).Handler, nil
}

// API provides registration of handlers for API routes.
type API struct {
	logger      *slog.Logger
	MetricStore storage.MetricStore
	Flags       map[string]string
	StartTime   time.Time
	BuildInfo   map[string]string

	// CORSHandler is optional and must be set before Register.
	CORSHandler func(http.Handler) http.Handler
}

// New returns a new API. The log.Logger can be nil, in which case no logging is performed.
func New(
	l *slog.Logger,
	ms storage.MetricStore,
	flags map[string]string,
	buildInfo map[string]string,
) *API {
	if l == nil {
		l = promslog.NewNopLogger()
	}

	return &API{
		StartTime:   time.Now(),
		logger:      l,
		MetricStore: ms,
		Flags:       flags,
		BuildInfo:   buildInfo,
	}
}

// Register registers the API handlers under their correct routes
// in the given router.
func (api *API) Register(r *route.Router) {
	wrap := func(handlerName string, f http.HandlerFunc) http.HandlerFunc {
		if api.CORSHandler != nil {
			f = api.CORSHandler(f).ServeHTTP
		}
		return handler.InstrumentWithCounter(
			handlerName,
			http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
				f(w, r)
			}),
		)
	}

	options := wrap("api/v1/options", func(http.ResponseWriter, *http.Request) {})
	r.Options("/status", options)
	r.Options("/metrics", options)
	r.Get("/status", wrap("api/v1/status", api.status))
	r.Get("/metrics", wrap("api/v1/metrics", api.metrics))
}

type metrics struct {
	Timestamp time.Time         `json:"time_stamp"`
	Type      string            `json:"type"`
	Help      string            `json:"help,omitempty"`
	Metrics   []encodableMetric `json:"metrics"`
}

func (api *API) metrics(w http.ResponseWriter, _ *http.Request) {
	familyMaps := api.MetricStore.GetMetricFamiliesMap()
	res := []any{}
	for _, v := range familyMaps {
		metricResponse := map[string]any{}
		metricResponse["labels"] = v.Labels
		metricResponse["last_push_successful"] = v.LastPushSuccess()
		for name, metricValues := range v.Metrics {
			metricFamily := metricValues.GetMetricFamily()
			uniqueMetrics := metrics{
				Type:      metricFamily.GetType().String(),
				Help:      metricFamily.GetHelp(),
				Timestamp: metricValues.Timestamp,
				Metrics:   makeEncodableMetrics(metricFamily.GetMetric(), metricFamily.GetType()),
			}
			metricResponse[name] = uniqueMetrics
		}
		res = append(res, metricResponse)
	}

	api.respond(w, res)
}

func (api *API) status(w http.ResponseWriter, _ *http.Request) {
	res := map[string]any{}
	res["flags"] = api.Flags
	res["start_time"] = api.StartTime
	res["build_information"] = api.BuildInfo

	api.respond(w, res)
}

type response struct {
	Status    status    `json:"status"`
	Data      any       `json:"data,omitempty"`
	ErrorType errorType `json:"errorType,omitempty"`
	Error     string    `json:"error,omitempty"`
}

func (api *API) respond(w http.ResponseWriter, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)

	b, err := json.Marshal(&response{
		Status: statusSuccess,
		Data:   data,
	})
	if err != nil {
		api.logger.Error("error marshaling JSON", "err", err)
		api.respondError(w, apiError{
			typ: errorBadData,
			err: err,
		}, "")
	}

	if _, err := w.Write(b); err != nil {
		api.logger.Error("failed to write data to connection", "err", err)
	}
}

func (api *API) respondError(w http.ResponseWriter, apiErr apiError, data any) {
	w.Header().Set("Content-Type", "application/json")

	switch apiErr.typ {
	case errorBadData:
		w.WriteHeader(http.StatusBadRequest)
	case errorInternal:
		w.WriteHeader(http.StatusInternalServerError)
	default:
		panic(fmt.Sprintf("unknown error type %q", apiErr.Error()))
	}

	b, err := json.Marshal(&response{
		Status:    statusError,
		ErrorType: apiErr.typ,
		Error:     apiErr.err.Error(),
		Data:      data,
	})
	if err != nil {
		return
	}
	api.logger.Error("API error", "err", apiErr.Error())

	if _, err := w.Write(b); err != nil {
		api.logger.Error("failed to write data to connection", "err", err)
	}
}

type encodableMetric map[string]any

func makeEncodableMetrics(metrics []*dto.Metric, metricsType dto.MetricType) []encodableMetric {
	jsonMetrics := make([]encodableMetric, len(metrics))

	for i, m := range metrics {

		metric := encodableMetric{}
		metric["labels"] = makeLabels(m)
		switch metricsType {
		case dto.MetricType_SUMMARY:
			metric["quantiles"] = makeQuantiles(m)
			metric["count"] = fmt.Sprint(m.GetSummary().GetSampleCount())
			metric["sum"] = fmt.Sprint(m.GetSummary().GetSampleSum())
		case dto.MetricType_HISTOGRAM:
			dtoH := m.GetHistogram()
			metric["sum"] = fmt.Sprint(dtoH.GetSampleSum())
			if len(dtoH.GetNegativeSpan())+len(dtoH.GetPositiveSpan()) > 0 {
				h, fh := histogram.NewModelHistogram(dtoH)
				if h == nil {
					// float histogram
					metric["count"] = fmt.Sprint(fh.Count)
					metric["buckets"] = histogram.BucketsAsJSON[float64](histogram.GetAPIFloatBuckets(fh))
				} else {
					metric["count"] = fmt.Sprint(h.Count)
					metric["buckets"] = histogram.BucketsAsJSON[uint64](histogram.GetAPIBuckets(h))
				}
			} else {
				metric["buckets"] = makeBuckets(m)
				if count := dtoH.GetSampleCountFloat(); count > 0 {
					metric["count"] = fmt.Sprint(count)
				} else {
					metric["count"] = fmt.Sprint(dtoH.GetSampleCount())
				}
			}
		default:
			metric["value"] = fmt.Sprint(getValue(m))
		}
		jsonMetrics[i] = metric
	}
	return jsonMetrics
}

func makeLabels(m *dto.Metric) map[string]string {
	result := map[string]string{}
	for _, lp := range m.Label {
		result[lp.GetName()] = lp.GetValue()
	}
	return result
}

func makeQuantiles(m *dto.Metric) map[string]string {
	result := map[string]string{}
	for _, q := range m.GetSummary().Quantile {
		result[fmt.Sprint(q.GetQuantile())] = fmt.Sprint(q.GetValue())
	}
	return result
}

func makeBuckets(m *dto.Metric) map[string]string {
	result := map[string]string{}
	for _, b := range m.GetHistogram().Bucket {
		if count := b.GetCumulativeCountFloat(); count > 0 {
			result[fmt.Sprint(b.GetUpperBound())] = fmt.Sprint(count)
		} else {
			result[fmt.Sprint(b.GetUpperBound())] = fmt.Sprint(b.GetCumulativeCount())
		}
	}
	return result
}

func getValue(m *dto.Metric) float64 {
	switch {
	case m.Gauge != nil:
		return m.GetGauge().GetValue()
	case m.Counter != nil:
		return m.GetCounter().GetValue()
	case m.Untyped != nil:
		return m.GetUntyped().GetValue()
	default:
		return 0
	}
}
