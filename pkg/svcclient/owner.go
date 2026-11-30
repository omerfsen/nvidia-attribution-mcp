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
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// Ported from nvidia-health-validation-mcp's owner.go, and widened to the wildcard
// listeners that would also receive a connection to the loopback address.

const tcpListen = "0A"

var errNoListener = errors.New("no listening socket on the configured address")

// listenerAddresses are the /proc/net/tcp{,6} local addresses whose listeners could take a
// connection to host:port. Every one present must belong to the owner.
func listenerAddresses(host string, port int) map[string][]string {
	p := fmt.Sprintf("%04X", port)

	if host == "::1" {
		return map[string][]string{
			"tcp6": {"00000000000000000000000001000000:" + p, "00000000000000000000000000000000:" + p},
		}
	}

	return map[string][]string{
		"tcp": {"0100007F:" + p, "00000000:" + p},
		// A dual-stack [::] listener, or one on ::ffff:127.0.0.1, also takes IPv4 connections.
		"tcp6": {"00000000000000000000000000000000:" + p, "0000000000000000FFFF00000100007F:" + p},
	}
}

// checkOwner, when an owner UID is set, refuses unless every listening socket that could
// take a connection to the Service address belongs to that user. It guards against another
// local user taking the port while the Service is down. It reads the network namespace this
// process runs in, so the server must share the Service's namespace. Off Linux there is no
// /proc/net, so the check refuses.
func (c *Client) checkOwner() error {
	if c.config.OwnerUID == nil {
		return nil
	}

	if runtime.GOOS != "linux" {
		return newError(KindWrongOwner, errors.New("the socket owner check needs Linux"))
	}

	owners, err := listenerOwners(c.config.ProcNet, c.config.Host, c.config.Port)
	if errors.Is(err, errNoListener) {
		return newError(KindNotRunning, err)
	}

	if err != nil {
		return newError(KindWrongOwner, err)
	}

	for _, uid := range owners {
		if uid != *c.config.OwnerUID {
			return newError(KindWrongOwner, fmt.Errorf("a listener on the Service port belongs to uid %d", uid))
		}
	}

	return nil
}

// listenerOwners returns the uid of each listening socket that could take host:port.
func listenerOwners(procNet, host string, port int) ([]uint32, error) {
	var owners []uint32

	for file, addresses := range listenerAddresses(host, port) {
		found, err := readListeners(filepath.Join(procNet, file), addresses)
		if errors.Is(err, os.ErrNotExist) && file == "tcp6" && host != "::1" {
			continue // no IPv6 in this namespace
		}

		if err != nil {
			return nil, err
		}

		owners = append(owners, found...)
	}

	if len(owners) == 0 {
		return nil, errNoListener
	}

	return owners, nil
}

func readListeners(path string, addresses []string) ([]uint32, error) {
	table, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", filepath.Base(path), err)
	}
	defer func() { _ = table.Close() }()

	var owners []uint32

	scanner := bufio.NewScanner(table)
	scanner.Scan() // the header

	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		// sl local rem st tx:rx tr:when retrnsmt uid ...
		if len(fields) < 8 || fields[3] != tcpListen || !matchesAny(fields[1], addresses) {
			continue
		}

		uid, err := strconv.ParseUint(fields[7], 10, 32)
		if err != nil {
			return nil, fmt.Errorf("reading the uid in %s: %w", filepath.Base(path), err)
		}

		owners = append(owners, uint32(uid))
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("reading %s: %w", filepath.Base(path), err)
	}

	return owners, nil
}

func matchesAny(local string, addresses []string) bool {
	for _, address := range addresses {
		if strings.EqualFold(local, address) {
			return true
		}
	}

	return false
}
