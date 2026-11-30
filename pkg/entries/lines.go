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

package entries

import (
	"strings"

	"github.com/omerfsen/nvidia-attribution-mcp/pkg/logroot"
	"github.com/omerfsen/nvidia-attribution-mcp/pkg/wire"
)

// Line is one entry of an observation found again in its window: the 1-based line it
// starts on, as this server splits the window, and the entry's text. Text is a copy, so a
// Line kept for later never keeps the whole decoded window alive.
type Line struct {
	Text   string
	Number int
}

// EntryLines finds the entries at the given 0-based indexes of the observation that
// Observation builds from the same window, with the same splitting and the same entry cap.
// Lines are numbered as the connector splits them: applog on "\n" only, syslog on "\n",
// "\r\n" and "\r", empty lines counted. An index with no entry is left out.
func EntryLines(row *logroot.Row, source string, data []byte, indexes []int) map[int]Line {
	out := map[int]Line{}
	if len(indexes) == 0 {
		return out
	}

	wanted := map[int]bool{}
	for _, i := range indexes {
		wanted[i] = true
	}

	text := DecodeReplace(data)

	if source == wire.SourceApplog {
		tail, _ := applogTail(text, maxEntries)
		// Every piece applogTail dropped ended at one "\n".
		offset := strings.Count(text[:len(text)-len(tail)], "\n")
		index := 0

		eachPiece(tail, func(piece string) {
			if wanted[index] {
				out[index] = Line{Number: offset + index + 1, Text: strings.Clone(piece)}
			}

			index++
		})

		return out
	}

	dated, _ := syslogCount(text, row.End, row.LineZone, nil)
	skip := max(dated-maxEntries, 0)
	number, index := 0, 0

	eachLine(text, func(line string) {
		number++

		if line == "" {
			return
		}

		if _, ok := LineTime(line, row.End, row.LineZone); !ok {
			return
		}

		if skip > 0 {
			skip--
			return
		}

		if wanted[index] {
			out[index] = Line{Number: number, Text: strings.Clone(line)}
		}

		index++
	})

	return out
}
