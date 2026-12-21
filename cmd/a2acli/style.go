// Copyright 2026 Google LLC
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

package main

import (
	"image/color"
	"os"
	"strings"

	"charm.land/lipgloss/v2"
)

// detectDarkBackground returns whether to select dark-theme Ayu tokens without
// sending blocking OSC terminal queries at startup. Honors COLORFGBG when set
// (e.g. "0;15" for light backgrounds) and defaults to dark.
func detectDarkBackground() bool {
	if fgbg := os.Getenv("COLORFGBG"); fgbg != "" {
		parts := strings.Split(fgbg, ";")
		if bg := strings.TrimSpace(parts[len(parts)-1]); bg == "7" || bg == "15" {
			return false
		}
	}
	return true
}

func adaptiveHex(lightHex, darkHex string) color.Color {
	return lipgloss.LightDark(detectDarkBackground())(lipgloss.Color(lightHex), lipgloss.Color(darkHex))
}

// shouldStyleOutput reports whether ANSI styles should be emitted for stdout.
// Returns false when stdout is not a TTY (pipes, tests, CI), NO_COLOR is set,
// or explicit plain-text output mode (-o text) is requested.
func shouldStyleOutput() bool {
	if os.Getenv("NO_COLOR") != "" || outputMode == "text" {
		return false
	}
	return isTTY()
}

// ttyStyle wraps a Lip Gloss v2 Style so Render automatically degrades to plain
// text when stdout is not a color-capable TTY (matching lipgloss v1 behavior).
type ttyStyle struct {
	style lipgloss.Style
}

func (s ttyStyle) Render(strs ...string) string {
	if !shouldStyleOutput() {
		return strings.Join(strs, " ")
	}
	return s.style.Render(strs...)
}

func (s ttyStyle) Lipgloss() lipgloss.Style {
	if !shouldStyleOutput() {
		return lipgloss.NewStyle()
	}
	return s.style
}

// UI Semantic Tokens based on the Tufte-inspired Design Philosophy and Ayu theme.
// These are aligned with the 'beads' project for cross-tool visual consistency.
var (
	// Accent is for primary navigation landmarks (Headers, Group Titles).
	StyleAccent = ttyStyle{lipgloss.NewStyle().Bold(true).Foreground(adaptiveHex(
		"#399ee6", // ayu light bright blue
		"#59c2ff", // ayu dark bright blue
	))}

	// Command is for scan-targets (Command names, Flags).
	// Uses subtle foreground colors to prioritize data-ink.
	StyleCommand = ttyStyle{lipgloss.NewStyle().Bold(true).Foreground(adaptiveHex(
		"#5c6166", // ayu light command grey
		"#bfbdb6", // ayu dark command grey
	))}

	// Muted is for de-emphasized metadata (Defaults, Types, Supplemental info).
	StyleMuted = ttyStyle{lipgloss.NewStyle().Foreground(adaptiveHex(
		"#828c99", // ayu light muted
		"#6c7680", // ayu dark muted
	))}

	// Pass is for successful A2A Task states (Completed).
	StylePass = ttyStyle{lipgloss.NewStyle().Bold(true).Foreground(adaptiveHex(
		"#86b300", // ayu light bright green
		"#c2d94c", // ayu dark bright green
	))}

	// Warn is for transient or concerning A2A Task states (Active, Pending).
	StyleWarn = ttyStyle{lipgloss.NewStyle().Bold(true).Foreground(adaptiveHex(
		"#f2ae49", // ayu light bright yellow
		"#ffb454", // ayu dark bright yellow
	))}

	// Fail is for terminal error A2A Task states (Failed, Rejected).
	StyleFail = ttyStyle{lipgloss.NewStyle().Bold(true).Foreground(adaptiveHex(
		"#f07171", // ayu light bright red
		"#f07178", // ayu dark bright red
	))}

	// ID is for high-value unique identifiers (TaskIDs, SkillIDs).
	// Using Ayu Cyan for identifiers helps them stand out from standard text.
	StyleID = ttyStyle{lipgloss.NewStyle().Foreground(adaptiveHex(
		"#46ba94", // ayu light cyan
		"#95e6cb", // ayu dark cyan
	))}

	// Artifact is for data products (Artifact Names, Files).
	StyleArtifact = ttyStyle{lipgloss.NewStyle().Bold(true).Underline(true).Foreground(adaptiveHex(
		"#000000",
		"#ffffff",
	))}
)
