package packcoverage

// Comparison reports changes in signed scenario declarations, not effectiveness.
type Comparison struct {
	Current          Report   `json:"current"`
	Previous         Report   `json:"previous"`
	ChangedScenarios []string `json:"changed_scenarios"`
}

// Compare compares the state and reason in two verified coverage reports.
func Compare(current, previous Report) Comparison {
	old := make(map[string]Scenario, len(previous.Scenarios))
	for _, scenario := range previous.Scenarios {
		old[scenario.EVID] = scenario
	}
	changed := make([]string, 0)
	for _, scenario := range current.Scenarios {
		prior := old[scenario.EVID]
		if scenario.State != prior.State || scenario.Reason != prior.Reason {
			changed = append(changed, scenario.EVID)
		}
	}
	return Comparison{Current: current, Previous: previous, ChangedScenarios: changed}
}
