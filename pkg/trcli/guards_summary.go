package trcli

import (
	"encoding/json"
	"errors"
	"io"
	"math"
	"regexp"
)

type guardsSummary struct {
	TP          int                      `json:"tp"`
	FP          int                      `json:"fp"`
	FN          int                      `json:"fn"`
	TN          int                      `json:"true_negatives"`
	Precision   float64                  `json:"precision"`
	Recall      float64                  `json:"recall"`
	ByType      map[string]guardTypeStat `json:"by_type"`
	DatasetID   string                   `json:"dataset_id,omitempty"`
	RevisionID  string                   `json:"revision_id,omitempty"`
	GatesPassed bool                     `json:"gates_passed"`
}

const guardSummaryMaxLabel = 64

var guardMetadata = regexp.MustCompile(`^[a-zA-Z0-9_.:-]*$`)

func guardSummaryLabelSafe(label string) bool {
	return len(label) <= guardSummaryMaxLabel && guardMetadata.MatchString(label)
}

func validGuardThresholds(minPrecision, minRecall float64) bool {
	for _, value := range []float64{minPrecision, minRecall} {
		if math.IsNaN(value) || value < 0 || value > 1 {
			return false
		}
	}
	return true
}

func scoreGuardSummary(rows []guardLabelRow) guardReport {
	return scoreGuards(rows, nil)
}

func guardCorpusSummaryReport(path string) (guardReport, error) {
	report, err := guardCorpusReport(path, scoreGuardSummary)
	if err != nil {
		return guardReport{}, errors.New("cannot load guard corpus")
	}
	return report, nil
}

func guardRevisionSummaryReport(source io.Reader) (guardReport, error) {
	report, err := guardRevisionReport(source, scoreGuardSummary)
	if err != nil {
		return guardReport{}, errors.New("invalid guard dataset revision")
	}
	return report, nil
}

func guardsSummaryFromReport(report guardReport, minPrecision, minRecall float64) (guardsSummary, error) {
	if !guardSummaryLabelSafe(report.DatasetID) || !guardSummaryLabelSafe(report.RevisionID) {
		return guardsSummary{}, errors.New("unsafe guard summary identifier")
	}
	for label := range report.ByType {
		if !guardSummaryLabelSafe(label) {
			return guardsSummary{}, errors.New("unsafe guard summary label")
		}
	}
	return guardsSummary{
		TP:          report.TP,
		FP:          report.FP,
		FN:          report.FN,
		TN:          report.TN,
		Precision:   report.Precision,
		Recall:      report.Recall,
		ByType:      report.ByType,
		DatasetID:   report.DatasetID,
		RevisionID:  report.RevisionID,
		GatesPassed: guardGateError(report, minPrecision, minRecall) == nil,
	}, nil
}

func writeGuardsSummary(out io.Writer, report guardReport, minPrecision, minRecall float64) error {
	summary, err := guardsSummaryFromReport(report, minPrecision, minRecall)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	if err := enc.Encode(summary); err != nil {
		return err
	}
	return guardGateError(report, minPrecision, minRecall)
}
