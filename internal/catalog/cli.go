package catalog

func CLIModels() []Model {
	return []Model{
		{
			Name:          "sonnet",
			Description:   "Claude Sonnet 5.6 — best balance of intelligence and speed",
			Strengths:     "general coding, complex reasoning, long context",
			ContextWindow: 200000,
			TPSEstimate:   80,
			Tags:          []string{"cli", "sonnet"},
		},
		{
			Name:          "opus",
			Description:   "Claude Opus 5.6 — most capable model for the hardest problems",
			Strengths:     "complex reasoning, expert coding, nuanced tasks",
			ContextWindow: 200000,
			TPSEstimate:   40,
			Tags:          []string{"cli", "opus"},
		},
		{
			Name:          "haiku",
			Description:   "Claude Haiku 5.5 — fastest model for quick answers",
			Strengths:     "fast responses, simple tasks, chat",
			ContextWindow: 200000,
			TPSEstimate:   150,
			Tags:          []string{"cli", "haiku"},
		},
		{
			Name:          "fable",
			Description:   "Claude Fable 5.2 — most capable for hardest and longest-running tasks",
			Strengths:     "complex reasoning, deep analysis, long-running tasks",
			ContextWindow: 200000,
			TPSEstimate:   45,
			Tags:          []string{"cli", "fable"},
		},
	}
}

func CLIDefaultModel() string {
	return "sonnet"
}

func CLICatalog() *Catalog {
	models := CLIModels()
	byName := make(map[string]Model, len(models))
	for _, m := range models {
		byName[m.Name] = m
	}
	return &Catalog{
		Models:       models,
		DefaultModel: CLIDefaultModel(),
		byName:       byName,
	}
}
