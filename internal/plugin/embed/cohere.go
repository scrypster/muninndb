package embed

import "context"

type CohereProvider struct{ embeddingClient }

type cohereEmbedRequest struct {
	Texts          []string `json:"texts"`
	Model          string   `json:"model"`
	InputType      string   `json:"input_type"`
	EmbeddingTypes []string `json:"embedding_types"`
}

func (*CohereProvider) Name() string { return "cohere" }

func (p *CohereProvider) Init(ctx context.Context, cfg ProviderHTTPConfig) (int, error) {
	if err := p.configure(p.Name(), cfg); err != nil {
		return 0, err
	}
	return p.finishProbe(p.embeddings(ctx, []string{dimensionProbe}))
}

func (p *CohereProvider) embeddings(ctx context.Context, texts []string) (embeddingRows, error) {
	request := cohereEmbedRequest{
		Texts:          texts,
		Model:          p.model,
		InputType:      "search_document",
		EmbeddingTypes: []string{"float"},
	}
	var response struct {
		Embeddings struct {
			Float embeddingRows `json:"float"`
		} `json:"embeddings"`
	}
	if err := p.post(ctx, "/v2/embed", request, &response); err != nil {
		return nil, err
	}
	return response.Embeddings.Float, nil
}

func (p *CohereProvider) EmbedBatch(ctx context.Context, texts []string) ([]float32, error) {
	rows, err := p.embeddings(ctx, texts)
	if err != nil {
		return nil, err
	}
	return rows.flatten(p.Name(), len(texts), p.dimension)
}

func (*CohereProvider) MaxBatchSize() int { return 96 }
