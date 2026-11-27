package config

import (
	"errors"
	"fmt"
	"time"
)

const defaultMaxProjectMB = 2048

const defaultMaxUserMB = 10240

const MaxDocsMB = 1 << 20 // 1 TB: a typo guard, not a limit anyone should reach

// DocsConf is the Docs feature. It decides where users' documents are kept
// and which models to download and run, so like tika it is set only in
// config.yaml.
type DocsConf struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
	// MaxProjectMB caps the originals in one project (default 2048).
	MaxProjectMB int `yaml:"max_project_mb,omitempty" json:"max_project_mb,omitempty"`
	// MaxUserMB caps the originals in all of an account's projects (default
	// 10240).
	MaxUserMB int `yaml:"max_user_mb,omitempty" json:"max_user_mb,omitempty"`
	// Users lets accounts with the user role have projects (default true).
	Users *bool `yaml:"users,omitempty" json:"users,omitempty"`
	// Embedder is the embedding model's preset (docsmodels.go), run as
	// doc-embedder; "" (the default) keeps search to keywords, so turning
	// Docs on never downloads a model by itself.
	Embedder string `yaml:"embedder,omitempty" json:"embedder,omitempty"`
	// Reranker is the reranking model's preset, run as doc-reranker; "" is
	// off.
	Reranker string `yaml:"reranker,omitempty" json:"reranker,omitempty"`
	// GPU is the card both run on (default 0, the first).
	GPU          *int `yaml:"gpu,omitempty" json:"gpu,omitempty"`
	EmbedderPort int  `yaml:"embedder_port,omitempty" json:"embedder_port,omitempty"`
	RerankerPort int  `yaml:"reranker_port,omitempty" json:"reranker_port,omitempty"`
	// EmbedderArgs and RerankerArgs go to their llama-server after the
	// preset's flags, replacing those they set again (-c, -np, -b, -ub,
	// --pooling); the global extra_args don't.
	EmbedderArgs []string `yaml:"embedder_args,omitempty" json:"embedder_args,omitempty"`
	RerankerArgs []string `yaml:"reranker_args,omitempty" json:"reranker_args,omitempty"`
	// RerankTop is how many candidates the reranker reads (10-100, default
	// 40); RerankSeconds how long it may take in a chat's search (2-30,
	// default 10) before the fused order stands.
	RerankTop     int `yaml:"rerank_top,omitempty" json:"rerank_top,omitempty"`
	RerankSeconds int `yaml:"rerank_seconds,omitempty" json:"rerank_seconds,omitempty"`
}

// RerankLimit is docs.rerank_seconds as a duration (0: the default).
func (c DocsConf) RerankLimit() time.Duration { return time.Duration(c.RerankSeconds) * time.Second }

func (c DocsConf) Check() error {
	var errs []error
	if c.MaxProjectMB < 0 || c.MaxProjectMB > MaxDocsMB {
		errs = append(errs, fmt.Errorf("docs.max_project_mb must be from 1 to %d (0 means %d)", MaxDocsMB, defaultMaxProjectMB))
	}
	if c.MaxUserMB < 0 || c.MaxUserMB > MaxDocsMB {
		errs = append(errs, fmt.Errorf("docs.max_user_mb must be from 1 to %d (0 means %d)", MaxDocsMB, defaultMaxUserMB))
	}
	errs = append(errs, c.checkModels()...)
	return errors.Join(errs...)
}

func (c DocsConf) Quota() DocQuota {
	p, u := c.MaxProjectMB, c.MaxUserMB
	if p == 0 {
		p = defaultMaxProjectMB
	}
	if u == 0 {
		u = defaultMaxUserMB
	}
	return DocQuota{ProjectBytes: int64(p) << 20, UserBytes: int64(u) << 20}
}

func (c DocsConf) UsersMay() bool { return c.Users == nil || *c.Users }

// DocQuota is what an account may store: bytes per project and per account.
type DocQuota struct {
	ProjectBytes, UserBytes int64
}

const RagRerankTop = 40 // candidates reranked (docs.rerank_top)

const minRerankTop = 10

const maxRerankTop = 100

const minRerankSeconds = 2

const maxRerankSeconds = 30

// RerankBudget is how long reranking may take in a search before the
// fusion order is kept instead (docs.rerank_seconds).
var RerankBudget = 10 * time.Second
