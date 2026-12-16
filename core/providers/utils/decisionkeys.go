package utils

import (
	"slices"
	"sort"
	"strconv"

	schemas "github.com/maximhq/bifrost/core/schemas"
)

// PrepareDecisionMessages checks the part types accepted by OpenAI or Typesafe
// and strips Gemini-only fields in the same pass. It returns the first unsupported
// type, or an empty string. Clone only changed slices to preserve fallback input.
func PrepareDecisionMessages(messages []schemas.DecisionInputMessage, provider schemas.ModelProvider) ([]schemas.DecisionInputMessage, string) {
	var out []schemas.DecisionInputMessage
	for i := range messages {
		msg := &messages[i]
		// OpenAI checks message content and passes through tool output types.
		// Typesafe checks the output instead of the content when one is present.
		parts, unsupported := prepareDecisionParts(msg.Content.Parts, provider, provider == schemas.OpenAI || msg.Output == nil)
		if unsupported != "" {
			return nil, unsupported
		}
		var output []schemas.DecisionInputPart
		if msg.Output != nil {
			output, unsupported = prepareDecisionParts(msg.Output.Parts, provider, provider == schemas.Typesafe)
			if unsupported != "" {
				return nil, unsupported
			}
		}
		if parts == nil && output == nil {
			continue
		}
		if out == nil {
			out = slices.Clone(messages)
		}
		if parts != nil {
			out[i].Content.Parts = parts
		}
		if output != nil {
			out[i].Output = new(*msg.Output)
			out[i].Output.Parts = output
		}
	}
	if out == nil {
		return messages, ""
	}
	return out, ""
}

// A nil slice means the original parts can be used unchanged.
func prepareDecisionParts(parts []schemas.DecisionInputPart, provider schemas.ModelProvider, checkType bool) ([]schemas.DecisionInputPart, string) {
	var out []schemas.DecisionInputPart
	for i := range parts {
		p := &parts[i]
		if checkType && !p.IsTextual() && !(provider == schemas.OpenAI && p.Type == schemas.DecisionInputPartTypeImage) {
			if p.Type == "" {
				return nil, "untyped"
			}
			return nil, p.Type
		}
		if len(p.Annotations) == 0 && (p.MimeType == nil || p.Type == schemas.DecisionInputPartTypeFile) &&
			p.Channels == nil && p.SampleRate == nil && p.Processing == nil && p.VideoName == nil {
			continue
		}
		if out == nil {
			out = slices.Clone(parts)
		}
		if p.Type != schemas.DecisionInputPartTypeFile {
			out[i].MimeType = nil
		}
		out[i].Annotations, out[i].Processing = nil, nil
		out[i].Channels, out[i].SampleRate, out[i].VideoName = nil, nil, nil
	}
	return out, ""
}

// Some decision providers key choices by option name and score levels by index
// instead of listing them (Typesafe's System One shape, and the emulation tool
// schema). These helpers convert between those keys and the normalized
// questions and answers.

// DecisionLevelDescription is a score level's description for a provider with
// no level labels. A level labelled by its index (or not at all) keeps its
// description; another label is folded in: alone when there is no
// description, as "label: description" for a text description, and as a
// {label, description} object otherwise.
func DecisionLevelDescription(index int, level schemas.DecisionLevel) interface{} {
	description := level.Description.Value()
	if level.Label == "" || level.Label == strconv.Itoa(index) {
		return description
	}
	if description == nil {
		return level.Label
	}
	if text, ok := description.(string); ok {
		return level.Label + ": " + text
	}
	return map[string]interface{}{"label": level.Label, "description": description}
}

// DecisionScoreLegend builds a score answer's legend, level index ->
// description, from the question's levels, so every provider that does not
// return a legend of its own (OpenAI, emulation) carries the same one
// Typesafe's models send. Nil for a question without levels.
func DecisionScoreLegend(question schemas.DecisionQuestion) map[string]any {
	if len(question.Levels) == 0 {
		return nil
	}
	legend := make(map[string]any, len(question.Levels))
	for i, level := range question.Levels {
		legend[strconv.Itoa(i)] = DecisionLevelDescription(i, level)
	}
	return legend
}

// DecisionChoiceForKey returns the value of the question's choice keyed key,
// so a boolean choice answers with its boolean, or key as a string when no
// choice matches.
func DecisionChoiceForKey(question schemas.DecisionQuestion, key string) schemas.DecisionScalar {
	for _, choice := range question.Choices {
		if choiceKey, err := choice.Key(); err == nil && choiceKey == key {
			return choice.Value
		}
	}
	return schemas.DecisionScalar{Str: &key}
}

// DecisionProbabilitiesFromKeys orders a distribution keyed by option name
// (choice) or level index (score) by the question's choices or levels; a
// score entry carries its level index as the value and the level's label. Keys
// no choice or level matches follow in sorted order, so nothing a provider
// returned is dropped: a numeric key of a score question as a number,
// "true"/"false" of a predicate as a boolean, and any other key as a string.
func DecisionProbabilitiesFromKeys(question schemas.DecisionQuestion, probabilities map[string]float64) []schemas.DecisionProbability {
	if len(probabilities) == 0 {
		return nil
	}
	ordered := make([]schemas.DecisionProbability, 0, len(probabilities))
	used := make(map[string]struct{}, len(probabilities))
	switch question.Type {
	case schemas.DecisionTypeChoice:
		for _, choice := range question.Choices {
			key, err := choice.Key()
			if err != nil {
				continue
			}
			if probability, ok := probabilities[key]; ok {
				if _, seen := used[key]; !seen {
					ordered = append(ordered, schemas.DecisionProbability{Value: choice.Value, Probability: probability})
					used[key] = struct{}{}
				}
			}
		}
	case schemas.DecisionTypeScore:
		for i, level := range question.Levels {
			key := strconv.Itoa(i)
			if probability, ok := probabilities[key]; ok {
				// A level written without a label is labelled by its index.
				index, label := float64(i), level.Label
				if label == "" {
					label = key
				}
				ordered = append(ordered, schemas.DecisionProbability{Value: schemas.DecisionScalar{Num: &index}, Label: &label, Probability: probability})
				used[key] = struct{}{}
			}
		}
	}
	rest := make([]string, 0, len(probabilities)-len(used))
	for key := range probabilities {
		if _, seen := used[key]; !seen {
			rest = append(rest, key)
		}
	}
	sort.Strings(rest)
	for _, key := range rest {
		ordered = append(ordered, schemas.DecisionProbability{Value: decisionKeyScalar(question.Type, key), Probability: probabilities[key]})
	}
	return ordered
}

// decisionKeyScalar is the value of a distribution key no choice or level
// matched.
func decisionKeyScalar(questionType schemas.DecisionType, key string) schemas.DecisionScalar {
	if questionType == schemas.DecisionTypeScore {
		if index, err := strconv.ParseFloat(key, 64); err == nil {
			return schemas.DecisionScalar{Num: &index}
		}
	}
	if questionType == schemas.DecisionTypePredicate && (key == "true" || key == "false") {
		value := key == "true"
		return schemas.DecisionScalar{Bool: &value}
	}
	return schemas.DecisionScalar{Str: &key}
}

// DecisionKeyedProbabilities keys a distribution by option name or level
// index. An entry without a value is skipped.
func DecisionKeyedProbabilities(probabilities []schemas.DecisionProbability) map[string]float64 {
	if len(probabilities) == 0 {
		return nil
	}
	keyed := make(map[string]float64, len(probabilities))
	for _, entry := range probabilities {
		if key, ok := entry.Value.Key(); ok {
			keyed[key] = entry.Probability
		}
	}
	return keyed
}
