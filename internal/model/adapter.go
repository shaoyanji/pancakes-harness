package model

import (
	"context"

	"pancakes-harness/internal/assembler"
)

type Adapter interface {
	Name() string
	StatelessCall(ctx context.Context, req Request) ([]byte, error)
}

// BudgetFor keeps existing adapters on the HTTP budget unless they provide
// their own transport-specific measurement.
func BudgetFor(adapter Adapter) assembler.Budget {
	if a, ok := adapter.(interface{ PacketBudget() assembler.Budget }); ok {
		return a.PacketBudget()
	}
	return assembler.Budget{}
}
