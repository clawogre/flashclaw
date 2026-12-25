package conversation

import (
	"errors"
	"fmt"

	"go.uber.org/zap"
)

// RequestBudgetExceeded preserves the numbers compared at a real local limit.
// Cause retains the existing error category and base error text.
type RequestBudgetExceeded struct {
	Cause        error
	Check, Unit  string
	Value, Limit int64
}

func (e *RequestBudgetExceeded) Error() string {
	text := fmt.Sprintf("%s (budget_value=%d, budget_limit=%d, budget_unit=%s)", e.Cause, e.Value, e.Limit, e.Unit)
	if e.Check == "image_request_estimate" && !errors.Is(e.Cause, ErrTickerRequestRoom) {
		text += "; this is a local estimate, not the model context window; use fewer images or configure model.image_request_token_budget"
	}
	return text
}
func (e *RequestBudgetExceeded) Unwrap() error { return e.Cause }

// TickerRequestOverBudget translates the provider error without losing its
// measured comparison. A limit without known figures remains unmeasured.
func TickerRequestOverBudget(err error) error {
	if budget, ok := errors.AsType[*RequestBudgetExceeded](err); ok {
		copy := *budget
		copy.Cause = ErrTickerRequestRoom
		return &copy
	}
	return ErrTickerRequestRoom
}

func RequestBudgetLogFields(err error) []zap.Field {
	if budget, ok := errors.AsType[*RequestBudgetExceeded](err); ok {
		return []zap.Field{zap.String("budget_check", budget.Check), zap.String("budget_unit", budget.Unit),
			zap.Int64("budget_value", budget.Value), zap.Int64("budget_limit", budget.Limit)}
	}
	return nil
}
