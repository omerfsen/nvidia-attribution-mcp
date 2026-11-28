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

package server

import (
	"encoding/json"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/omerfsen/nvidia-attribution-mcp/pkg/settings"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/svcclient"
)

// The packaging files go stale silently: server.json, the Dockerfile, the permission manifest
// (deploy/mcp.sh, deploy/service.sh) and the README are each checked against the code here,
// and against each other.
const (
	serverJSONPath    = "../../server.json"
	dockerfilePath    = "../../Dockerfile"
	readmePath        = "../../README.md"
	manifestPath      = "../../deploy/mcp.sh"
	serviceScriptPath = "../../deploy/service.sh"
)

type serverJSON struct {
	Name     string `json:"name"`
	Version  string `json:"version"`
	Packages []struct {
		RegistryType     string `json:"registryType"`
		Identifier       string `json:"identifier"`
		RuntimeArguments []struct {
			Type  string `json:"type"`
			Name  string `json:"name"`
			Value string `json:"value"`
		} `json:"runtimeArguments"`
		EnvironmentVariables []struct {
			Name    string `json:"name"`
			Default string `json:"default"`
		} `json:"environmentVariables"`
		Transport struct {
			Type string `json:"type"`
		} `json:"transport"`
	} `json:"packages"`
}

func readServerJSON(t *testing.T) serverJSON {
	t.Helper()

	raw, err := os.ReadFile(serverJSONPath)
	require.NoError(t, err)

	var parsed serverJSON
	require.NoError(t, json.Unmarshal(raw, &parsed))
	require.Len(t, parsed.Packages, 1)

	return parsed
}

func readText(t *testing.T, path string) string {
	t.Helper()

	raw, err := os.ReadFile(path)
	require.NoError(t, err)

	return string(raw)
}

// manifestRun is the docker run line deploy/mcp.sh executes: its flags as name=value, with the
// script's variables written as server.json's {variables}, and its fixed -e settings.
func manifestRun(t *testing.T) (flags []string, fixedEnv map[string]string, image string) {
	t.Helper()

	script := readText(t, manifestPath)
	block := regexp.MustCompile(`(?s)\nexec docker run --rm -i \\\n(.*?)\n\t"\$image" "\$@"\n`).FindStringSubmatch(script)
	require.NotNil(t, block, "deploy/mcp.sh has no exec docker run line")

	fixedEnv = map[string]string{}

	for _, line := range strings.Split(block[1], "\n") {
		line = strings.TrimSuffix(strings.TrimSpace(line), " \\")

		switch {
		case line == `"${tunables[@]}"`:
		case strings.HasPrefix(line, "-e "):
			name, value, ok := strings.Cut(strings.TrimPrefix(line, "-e "), "=")
			require.True(t, ok, "%q", line)
			fixedEnv[name] = value
		case strings.HasPrefix(line, "--"):
			line = strings.NewReplacer(`"$service"`, "{service_container}", `"$root"`, "{log_root}").Replace(line)
			require.NotContains(t, line, "$", "every variable in a flag must map to a server.json variable")
			flags = append(flags, line)
		default:
			require.Failf(t, "unexpected line in the docker run block", "%q", line)
		}
	}

	m := regexp.MustCompile(`\nimage=\$\{ATTRIBUTION_DEPLOY_IMAGE:-([^}]+)\}\n`).FindStringSubmatch(script)
	require.NotNil(t, m)

	return flags, fixedEnv, m[1]
}

// server.json must name exactly the settings the code reads, and its image tag is its version.
func TestServerJSONNamesEverySetting(t *testing.T) {
	parsed := readServerJSON(t)
	pkg := parsed.Packages[0]

	named := []string{}
	for _, variable := range pkg.EnvironmentVariables {
		named = append(named, variable.Name)
	}

	assert.ElementsMatch(t, settings.Names(), named)
	assert.Equal(t, "oci", pkg.RegistryType)
	assert.Equal(t, "stdio", pkg.Transport.Type)
	assert.Equal(t, "docker.io/omerfsen/nvidia-attribution-mcp:"+parsed.Version, pkg.Identifier,
		"the image tag must be the server.json version")
	assert.Equal(t, "io.github.omerfsen/nvidia-attribution-mcp", parsed.Name)
}

// A client installing from the Registry runs the image exactly as the permission manifest
// does: the same flags in the same order, and the manifest's fixed settings as server.json's
// defaults. The manifest's default image is the server.json release.
func TestServerJSONRunsTheImageLikeTheManifest(t *testing.T) {
	parsed := readServerJSON(t)
	pkg := parsed.Packages[0]

	registry := []string{}

	for _, argument := range pkg.RuntimeArguments {
		assert.Equal(t, "named", argument.Type)
		registry = append(registry, argument.Name+"="+argument.Value)
	}

	flags, fixedEnv, image := manifestRun(t)
	assert.Equal(t, flags, registry)
	assert.Equal(t, pkg.Identifier, image)

	defaults := map[string]string{}
	for _, variable := range pkg.EnvironmentVariables {
		defaults[variable.Name] = variable.Default
	}

	require.Equal(t, []string{settings.EnvServiceUID, settings.EnvServiceURL}, slices.Sorted(maps.Keys(fixedEnv)))

	for name, value := range fixedEnv {
		assert.Equal(t, value, defaults[name], "%s", name)
	}

	assert.Equal(t, "/logs", defaults[settings.EnvLogRoot])
	assert.Contains(t, readText(t, dockerfilePath), "\nENV "+settings.EnvLogRoot+"=/logs\n")
	assert.Contains(t, flags, "--mount=type=bind,src={log_root},dst=/logs,readonly")

	// Every setting the manifest passes through is a real one, and none of them can move
	// the target or the log root.
	tunables := regexp.MustCompile(`(?s)\nfor name in (.*?); do\n`).FindStringSubmatch(readText(t, manifestPath))
	require.NotNil(t, tunables)

	passed := strings.Fields(strings.NewReplacer("\\", " ").Replace(tunables[1]))
	for _, name := range passed {
		assert.Contains(t, settings.Names(), name)
	}

	assert.ElementsMatch(t, passed, withoutNames(settings.Names(),
		settings.EnvLogRoot, settings.EnvServiceURL, settings.EnvServiceUID))
}

// The uid the server's owner check is told is the uid deploy/service.sh runs the Service as,
// and the Service listens where the server is told to send.
func TestTheServiceUIDAndAddressAgree(t *testing.T) {
	_, fixedEnv, _ := manifestRun(t)
	service := readText(t, serviceScriptPath)

	assert.Contains(t, service, "\n\t--user="+fixedEnv[settings.EnvServiceUID]+":"+fixedEnv[settings.EnvServiceUID]+" \\\n")
	assert.Contains(t, service, "\n\t--network=none \\\n")
	assert.Equal(t, "http://127.0.0.1:8000", fixedEnv[settings.EnvServiceURL])
	assert.Contains(t, service, "--host 127.0.0.1 --port 8000 --workers 1")
}

// The permission manifest lists exactly the six method and path pairs pkg/svcclient can send
// (TestClientSendsOnlyTheSixRoutes and TestGuardRefusesEverythingElse prove the client sends
// nothing else).
func TestTheManifestListsTheSixRoutes(t *testing.T) {
	routes := []string{}

	for _, m := range regexp.MustCompile(`(?m)^#   route: (.+)$`).FindAllStringSubmatch(readText(t, manifestPath), -1) {
		routes = append(routes, m[1])
	}

	assert.Equal(t, svcclient.Routes(), routes)
}

// The Registry matches the image to server.json by this label.
func TestTheImageLabelMatchesServerJSON(t *testing.T) {
	dockerfile := readText(t, dockerfilePath)

	assert.Contains(t, dockerfile, "\nLABEL io.modelcontextprotocol.server.name=\""+readServerJSON(t).Name+"\"\n")
	assert.Contains(t, dockerfile, "\nUSER 65532:65532\n")

	for _, from := range regexp.MustCompile(`(?m)^FROM .*$`).FindAllString(dockerfile, -1) {
		assert.Regexp(t, `@sha256:[0-9a-f]{64}( AS [a-z]+)?$`, from, "every base is pinned by digest")
	}
}

func TestTheReadmeListsEveryToolAndSetting(t *testing.T) {
	readme := readText(t, readmePath)

	for _, name := range append(append([]string{}, allTools...), settings.Names()...) {
		assert.Contains(t, readme, "`"+name+"`", "README.md does not mention %s", name)
	}

	assert.Contains(t, readme, CredentialClaim)
}

func withoutNames(names []string, drop ...string) []string {
	return slices.DeleteFunc(slices.Clone(names), func(name string) bool { return slices.Contains(drop, name) })
}
