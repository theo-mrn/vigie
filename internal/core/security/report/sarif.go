package report

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/theo-mrn/vigie/internal/core/security"
)

const sarifSchema = "https://raw.githubusercontent.com/oasis-tcs/sarif-spec/main/sarif-2.1/schema/sarif-schema-2.1.0.json"

type sarifLog struct {
	Schema  string     `json:"$schema"`
	Version string     `json:"version"`
	Runs    []sarifRun `json:"runs"`
}

type sarifRun struct {
	Tool    sarifTool     `json:"tool"`
	Results []sarifResult `json:"results"`
}

type sarifTool struct {
	Driver sarifDriver `json:"driver"`
}

type sarifDriver struct {
	Name           string      `json:"name"`
	Version        string      `json:"version,omitempty"`
	InformationURI string      `json:"informationUri"`
	Rules          []sarifRule `json:"rules"`
}

type sarifRule struct {
	ID               string            `json:"id"`
	ShortDescription sarifMessage      `json:"shortDescription"`
	FullDescription  *sarifMessage     `json:"fullDescription,omitempty"`
	Help             *sarifMessage     `json:"help,omitempty"`
	Properties       map[string]string `json:"properties,omitempty"`
}

type sarifResult struct {
	RuleID              string            `json:"ruleId"`
	Level               string            `json:"level"`
	Message             sarifMessage      `json:"message"`
	Locations           []sarifLocation   `json:"locations"`
	PartialFingerprints map[string]string `json:"partialFingerprints,omitempty"`
	Properties          map[string]string `json:"properties,omitempty"`
}

type sarifMessage struct {
	Text string `json:"text"`
}

type sarifLocation struct {
	PhysicalLocation *sarifPhysicalLocation `json:"physicalLocation,omitempty"`
	LogicalLocations []sarifLogicalLocation `json:"logicalLocations,omitempty"`
}

type sarifPhysicalLocation struct {
	ArtifactLocation sarifArtifactLocation `json:"artifactLocation"`
	Region           *sarifRegion          `json:"region,omitempty"`
}

type sarifArtifactLocation struct {
	URI string `json:"uri"`
}

type sarifRegion struct {
	StartLine int `json:"startLine"`
}

type sarifLogicalLocation struct {
	FullyQualifiedName string `json:"fullyQualifiedName"`
	Kind               string `json:"kind"`
}

// FormatSARIF encodes findings as SARIF 2.1.0 JSON suitable for GitHub Code
// Scanning and GitLab Security Dashboard.
func FormatSARIF(findings []security.Finding, locs map[string]Location, toolVersion string) ([]byte, error) {
	sorted := append([]security.Finding(nil), findings...)
	slices.SortFunc(sorted, security.CompareFindings)

	ruleMap := map[string]sarifRule{}
	results := make([]sarifResult, 0, len(sorted))
	for _, f := range sorted {
		if _, ok := ruleMap[f.RuleID]; !ok {
			sr := sarifRule{
				ID:               f.RuleID,
				ShortDescription: sarifMessage{Text: f.Title},
				Properties: map[string]string{
					"security-severity": sarifScore(f.Severity),
					"source":            f.Source,
				},
			}
			if f.Detail != "" {
				sr.FullDescription = &sarifMessage{Text: f.Detail}
			}
			if f.Fix != "" {
				sr.Help = &sarifMessage{Text: f.Fix}
			}
			ruleMap[f.RuleID] = sr
		}

		msg := f.Title
		if f.Detail != "" {
			msg = f.Title + ": " + f.Detail
		}
		uri := "k8s/" + f.Target.String()
		var region *sarifRegion
		if loc, ok := locs[RefKey(f.Target)]; ok && loc.File != "" && loc.File != "<stdin>" {
			uri = loc.File
			if loc.Line > 0 {
				region = &sarifRegion{StartLine: loc.Line}
			}
		}
		res := sarifResult{
			RuleID:  f.RuleID,
			Level:   sarifLevel(f.Severity),
			Message: sarifMessage{Text: msg},
			Locations: []sarifLocation{{
				PhysicalLocation: &sarifPhysicalLocation{
					ArtifactLocation: sarifArtifactLocation{URI: uri},
					Region:           region,
				},
				LogicalLocations: []sarifLogicalLocation{{
					FullyQualifiedName: f.Target.String(),
					Kind:               "kubernetes-resource",
				}},
			}},
			PartialFingerprints: map[string]string{
				"primaryLocationLineHash": Fingerprint(f),
			},
			Properties: map[string]string{
				"security-severity": sarifScore(f.Severity),
				"vigie-source":      f.Source,
			},
		}
		results = append(results, res)
	}

	rules := make([]sarifRule, 0, len(ruleMap))
	for _, r := range ruleMap {
		rules = append(rules, r)
	}
	slices.SortFunc(rules, func(a, b sarifRule) int {
		return strings.Compare(a.ID, b.ID)
	})

	doc := sarifLog{
		Schema:  sarifSchema,
		Version: "2.1.0",
		Runs: []sarifRun{{
			Tool: sarifTool{
				Driver: sarifDriver{
					Name:           "vigie",
					Version:        toolVersion,
					InformationURI: "https://github.com/theo-mrn/vigie",
					Rules:          rules,
				},
			},
			Results: results,
		}},
	}
	return json.MarshalIndent(doc, "", "  ")
}

func sarifLevel(s security.Severity) string {
	switch s {
	case security.SeverityCritical, security.SeverityHigh:
		return "error"
	case security.SeverityMedium:
		return "warning"
	default:
		return "note"
	}
}

func sarifScore(s security.Severity) string {
	switch s {
	case security.SeverityCritical:
		return "9.5"
	case security.SeverityHigh:
		return "7.5"
	case security.SeverityMedium:
		return "5.5"
	case security.SeverityLow:
		return "3.0"
	default:
		return "1.0"
	}
}
