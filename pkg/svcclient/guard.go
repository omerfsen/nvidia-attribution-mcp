// Copyright (c) 2026, Omer Sen.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package svcclient

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
)

// The six method and path pairs this server may send, as path templates. Nothing else
// leaves the process: never /latest (it would follow a future major version), /v1 or
// /metrics. The permission manifest must list exactly these six.
const (
	RouteHealthz     = "GET /v2/healthz"
	RouteOpenAPI     = "GET /openapi.json"
	RouteCreate      = "POST /v2/attributor"
	RouteObservation = "POST /v2/attributor/{att_id}/observation"
	RouteAttribution = "GET /v2/attributor/{att_id}/attribution"
	RouteDelete      = "DELETE /v2/attributor/{att_id}"
)

// Routes lists the six pairs.
func Routes() []string {
	return []string{RouteHealthz, RouteOpenAPI, RouteCreate, RouteObservation, RouteAttribution, RouteDelete}
}

// The attributor ID is str(hash(info)): an md5 reduced modulo 2^61-1, so decimal digits.
var attributorIDPattern = regexp.MustCompile(`^[0-9]{1,20}$`)

// A version as the Service writes it, such as 2.0.0 or 2.1.0rc1. Only its major part is read.
var versionPattern = regexp.MustCompile(`^[0-9]{1,4}(\.[0-9A-Za-z+-]{1,16}){0,3}$`)

// The two attribution queries: everything, or (after an answer over the cap) the verdict only.
const (
	queryFull    = "include_decision_graph=true&include_interesting=true"
	queryVerdict = "include_decision_graph=false&include_interesting=false"
)

// guard is the last RoundTripper before the network. It refuses any request that is not one
// of the six pairs, to any host but the configured one, or with a credential header.
type guard struct {
	next http.RoundTripper
	host string
}

func (g guard) RoundTrip(request *http.Request) (*http.Response, error) {
	if _, err := allowed(request, g.host); err != nil {
		if request.Body != nil {
			_ = request.Body.Close()
		}

		return nil, newError(KindRefusedRequest, err)
	}

	return g.next.RoundTrip(request)
}

// allowed returns the route of an allowed request, or why it is refused.
func allowed(request *http.Request, host string) (string, error) {
	u := request.URL

	switch {
	case u.Scheme != "http" || u.Host != host || u.User != nil || u.Opaque != "" || u.Fragment != "":
		return "", fmt.Errorf("request to %q refused: only the configured Service address", u.Redacted())
	case u.RawPath != "" || strings.Contains(u.Path, "//"):
		return "", fmt.Errorf("escaped or doubled path refused")
	case request.Header.Get("Authorization") != "" || request.Header.Get("Cookie") != "" ||
		request.Header.Get("Proxy-Authorization") != "":
		return "", fmt.Errorf("credential header refused: this server sends none")
	}

	route := routeOf(request.Method, u.Path)
	if route == "" {
		return "", fmt.Errorf("%s %s is not one of the six /v2 calls", request.Method, u.Path)
	}

	query := u.RawQuery
	if route == RouteAttribution {
		if query != queryFull && query != queryVerdict {
			return "", fmt.Errorf("attribution query %q refused", query)
		}
	} else if query != "" || u.ForceQuery {
		return "", fmt.Errorf("a query on %s refused", route)
	}

	return route, nil
}

// routeOf maps a method and path to its template, or "".
func routeOf(method, path string) string {
	switch {
	case method == http.MethodGet && path == "/v2/healthz":
		return RouteHealthz
	case method == http.MethodGet && path == "/openapi.json":
		return RouteOpenAPI
	case method == http.MethodPost && path == "/v2/attributor":
		return RouteCreate
	}

	rest, ok := strings.CutPrefix(path, "/v2/attributor/")
	if !ok {
		return ""
	}

	id, tail, _ := strings.Cut(rest, "/")
	if !attributorIDPattern.MatchString(id) {
		return ""
	}

	switch {
	case method == http.MethodPost && tail == "observation":
		return RouteObservation
	case method == http.MethodGet && tail == "attribution":
		return RouteAttribution
	case method == http.MethodDelete && tail == "" && !strings.HasSuffix(rest, "/"):
		return RouteDelete
	}

	return ""
}
