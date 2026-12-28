package embed

import "context"

type GoogleProvider struct{ embeddingClient }

type googleContent struct {
	Parts []googlePart `json:"parts"`
}

type googlePart struct {
	Text string `json:"text"`
}

type googleEmbedding struct {
	Values embedding `json:"values"`
}

type googleBatchEmbedItem struct {
	Model   string        `json:"model"`
	Content googleContent `json:"content"`
}

func (*GoogleProvider) Name() string { return "google" }

func (p *GoogleProvider) Init(ctx context.Context, cfg ProviderHTTPConfig) (int, error) {
	if err := p.configure(p.Name(), cfg); err != nil {
		return 0, err
	}
	request := struct {
		Content googleContent `json:"content"`
	}{googleContent{Parts: []googlePart{{Text: dimensionProbe}}}}
	var response struct {
		Embedding googleEmbedding `json:"embedding"`
	}
	err := p.post(ctx, "/v1beta/models/"+p.model+":embedContent", request, &response)
	return p.finishProbe(embeddingRows{response.Embedding.Values}, err)
}

func (p *GoogleProvider) EmbedBatch(ctx context.Context, texts []string) ([]float32, error) {
	request := struct {
		Requests []googleBatchEmbedItem `json:"requests"`
	}{make([]googleBatchEmbedItem, len(texts))}
	for i, text := range texts {
		request.Requests[i] = googleBatchEmbedItem{
			Model:   "models/" + p.model,
			Content: googleContent{Parts: []googlePart{{Text: text}}},
		}
	}
	var response struct {
		Embeddings []googleEmbedding `json:"embeddings"`
	}
	if err := p.post(ctx, "/v1beta/models/"+p.model+":batchEmbedContents", request, &response); err != nil {
		return nil, err
	}
	rows := make(embeddingRows, len(response.Embeddings))
	for i, item := range response.Embeddings {
		rows[i] = item.Values
	}
	return rows.flatten(p.Name(), len(texts), p.dimension)
}

func (*GoogleProvider) MaxBatchSize() int { return 100 }
