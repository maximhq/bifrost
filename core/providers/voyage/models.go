package voyage

import (
	"slices"
	"strings"
)

// voyageEndpoint is the Voyage API surface a model is served by.
type voyageEndpoint int

const (
	endpointEmbeddings voyageEndpoint = iota
	endpointContextualized
	endpointMultimodal
	endpointRerank
)

func (e voyageEndpoint) String() string {
	switch e {
	case endpointEmbeddings:
		return "text embedding"
	case endpointContextualized:
		return "contextualized embedding"
	case endpointMultimodal:
		return "multimodal embedding"
	case endpointRerank:
		return "rerank"
	}
	return "unknown"
}

// matryoshkaDimensions are the output_dimension values Voyage's flexible-dimension models accept.
var matryoshkaDimensions = []int{256, 512, 1024, 2048}

// fixedDimensions is the only output dimension of the fixed-size models.
var fixedDimensions = []int{1024}

// voyageModel is one Voyage model and the request features it accepts. A model outside voyageModels
// has only its endpoint set and known false: Voyage validates the rest.
type voyageModel struct {
	endpoint   voyageEndpoint
	known      bool  // listed in voyageModels, so the fields below are authoritative
	dimensions []int // accepted output_dimension values; empty for rerankers
	quantized  bool  // accepts output_dtype other than float
	video      bool  // multimodal models only: accepts video parts
}

// voyageModels lists the models whose capabilities are checked before a request is made, keyed by
// the exact name sent to Voyage. It is a hint: a name outside it is sent as given, to the endpoint
// its family prefix selects, and Voyage accepts or rejects it. There is no default model.
var voyageModels = map[string]voyageModel{
	"voyage-4-large":   {endpoint: endpointEmbeddings, dimensions: matryoshkaDimensions, quantized: true},
	"voyage-4":         {endpoint: endpointEmbeddings, dimensions: matryoshkaDimensions, quantized: true},
	"voyage-4-lite":    {endpoint: endpointEmbeddings, dimensions: matryoshkaDimensions, quantized: true},
	"voyage-code-4":    {endpoint: endpointEmbeddings, dimensions: matryoshkaDimensions, quantized: true},
	"voyage-3-large":   {endpoint: endpointEmbeddings, dimensions: matryoshkaDimensions, quantized: true},
	"voyage-3.5":       {endpoint: endpointEmbeddings, dimensions: matryoshkaDimensions, quantized: true},
	"voyage-3.5-lite":  {endpoint: endpointEmbeddings, dimensions: matryoshkaDimensions, quantized: true},
	"voyage-code-3":    {endpoint: endpointEmbeddings, dimensions: matryoshkaDimensions, quantized: true},
	"voyage-finance-2": {endpoint: endpointEmbeddings, dimensions: fixedDimensions},
	"voyage-law-2":     {endpoint: endpointEmbeddings, dimensions: fixedDimensions},

	"voyage-context-4": {endpoint: endpointContextualized, dimensions: matryoshkaDimensions},
	"voyage-context-3": {endpoint: endpointContextualized, dimensions: matryoshkaDimensions},

	"voyage-multimodal-3.5": {endpoint: endpointMultimodal, dimensions: matryoshkaDimensions, video: true},
	"voyage-multimodal-3":   {endpoint: endpointMultimodal, dimensions: fixedDimensions},

	"rerank-3":        {endpoint: endpointRerank},
	"rerank-3-lite":   {endpoint: endpointRerank},
	"rerank-2.5":      {endpoint: endpointRerank},
	"rerank-2.5-lite": {endpoint: endpointRerank},
}

// lookupModel resolves a model name. Names are matched exactly (after trimming surrounding
// spaces): Voyage model names are case-sensitive. A listed model carries its capabilities; any other
// name is served by the endpoint its family prefix selects.
func lookupModel(name string) (string, voyageModel) {
	name = strings.TrimSpace(name)
	if m, ok := voyageModels[name]; ok {
		m.known = true
		return name, m
	}
	return name, voyageModel{endpoint: endpointForName(name)}
}

// endpointForName picks the Voyage endpoint for a model name by its family prefix; every other name
// goes to the text embedding endpoint.
func endpointForName(name string) voyageEndpoint {
	switch {
	case strings.HasPrefix(name, "voyage-context-"):
		return endpointContextualized
	case strings.HasPrefix(name, "voyage-multimodal-"):
		return endpointMultimodal
	case strings.HasPrefix(name, "rerank-"):
		return endpointRerank
	}
	return endpointEmbeddings
}

// acceptsDimension reports whether output_dimension d is valid for the model. A model that is not
// listed accepts any value: Voyage validates it.
func (m voyageModel) acceptsDimension(d int) bool {
	return !m.known || slices.Contains(m.dimensions, d)
}
