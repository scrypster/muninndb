package embed

import (
	"context"
	"errors"
	"fmt"
	"strconv"
)

type OpenAIProvider struct{ openAICompatible }
type JinaProvider struct{ openAICompatible }
type MistralProvider struct{ openAICompatible }
type VoyageProvider struct{ openAICompatible }

func (*OpenAIProvider) Name() string  { return "openai" }
func (*JinaProvider) Name() string    { return "jina" }
func (*MistralProvider) Name() string { return "mistral" }
func (*VoyageProvider) Name() string  { return "voyage" }

func (*OpenAIProvider) MaxBatchSize() int  { return 2048 }
func (*JinaProvider) MaxBatchSize() int    { return 2048 }
func (*MistralProvider) MaxBatchSize() int { return 512 }
func (*VoyageProvider) MaxBatchSize() int  { return 128 }

func (p *OpenAIProvider) Init(ctx context.Context, cfg ProviderHTTPConfig) (int, error) {
	return p.init(ctx, cfg, p.Name())
}

func (p *JinaProvider) Init(ctx context.Context, cfg ProviderHTTPConfig) (int, error) {
	return p.init(ctx, cfg, p.Name())
}

func (p *MistralProvider) Init(ctx context.Context, cfg ProviderHTTPConfig) (int, error) {
	return p.init(ctx, cfg, p.Name())
}

func (p *VoyageProvider) Init(ctx context.Context, cfg ProviderHTTPConfig) (int, error) {
	return p.init(ctx, cfg, p.Name())
}

type openAICompatible struct{ embeddingClient }

func (p *openAICompatible) init(ctx context.Context, cfg ProviderHTTPConfig, name string) (int, error) {
	if err := p.configure(name, cfg); err != nil {
		return 0, err
	}
	return p.finishProbe(p.embeddings(ctx, []string{dimensionProbe}))
}

func (p *openAICompatible) EmbedBatch(ctx context.Context, texts []string) ([]float32, error) {
	rows, err := p.embeddings(ctx, texts)
	if err != nil {
		return nil, err
	}
	return rows.flatten(p.name, len(texts), p.dimension)
}

type embeddingIndex struct {
	value   int
	present bool
}

func (i *embeddingIndex) UnmarshalJSON(data []byte) error {
	value, err := strconv.Atoi(string(data))
	if err != nil {
		return errors.New("invalid embedding index")
	}
	i.value, i.present = value, true
	return nil
}

func (p *openAICompatible) embeddings(ctx context.Context, texts []string) (embeddingRows, error) {
	request := struct {
		Model string   `json:"model"`
		Input []string `json:"input"`
	}{p.model, texts}
	var response struct {
		Data []struct {
			Embedding embedding      `json:"embedding"`
			Index     embeddingIndex `json:"index"`
		} `json:"data"`
	}
	if err := p.post(ctx, "/v1/embeddings", request, &response); err != nil {
		return nil, err
	}
	rows := make(embeddingRows, len(response.Data))
	for i, item := range response.Data {
		if item.Index.present != response.Data[0].Index.present {
			return nil, fmt.Errorf("%s embed: inconsistent use of indexes", p.name)
		}
		position := i
		if item.Index.present {
			position = item.Index.value
			if position < 0 || position >= len(rows) {
				return nil, fmt.Errorf("%s embed: index out of range at row %d", p.name, i)
			}
			if rows[position] != nil {
				return nil, fmt.Errorf("%s embed: duplicate index at row %d", p.name, i)
			}
		}
		rows[position] = item.Embedding
	}
	return rows, nil
}
