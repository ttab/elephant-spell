package internal

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/ttab/elephant-api/spell"
	"github.com/ttab/elephant-spell/postgres"
	"github.com/ttab/elephantine/pg"
	"github.com/ttab/elephantine/rpc"
)

// ruleDataFromRPC builds the stored guard data for a rule, or nil when there
// are no guards.
func ruleDataFromRPC(r *spell.Rule) *postgres.RuleData {
	if len(r.Before) == 0 && len(r.After) == 0 &&
		len(r.NotBefore) == 0 && len(r.NotAfter) == 0 && !r.CaseSensitive {
		return nil
	}

	return &postgres.RuleData{
		Before:        r.Before,
		After:         r.After,
		NotBefore:     r.NotBefore,
		NotAfter:      r.NotAfter,
		CaseSensitive: r.CaseSensitive,
	}
}

// ListRules implements spell.Rules.
func (a *Application) ListRules(
	ctx context.Context, req *spell.ListRulesRequest,
) (*spell.ListRulesResponse, error) {
	_, err := requireWriteScope(ctx)
	if err != nil {
		return nil, err
	}

	if strings.Contains(req.Query, "%") {
		return nil, rpc.InvalidArgument("query", "query cannot contain '%'")
	}

	var pattern string

	if req.Query != "" {
		pattern = "%" + req.Query + "%"
	}

	status, err := entryStatusFilter(req.Status)
	if err != nil {
		return nil, err
	}

	limit, offset, err := pageWindow(req.Page, req.PageSize)
	if err != nil {
		return nil, err
	}

	rows, err := a.q.ListRules(ctx, postgres.ListRulesParams{
		Language: pg.TextOrNull(lookupLanguage(req.Language)),
		Query:    pg.TextOrNull(pattern),
		Status:   status,
		Limit:    limit,
		Offset:   offset,
	})
	if err != nil {
		return nil, rpc.Internalf("read from database: %w", err)
	}

	res := spell.ListRulesResponse{
		Rules: make([]*spell.Rule, len(rows)),
	}

	for i, row := range rows {
		rule, err := ruleToRPC(row)
		if err != nil {
			return nil, rpc.Internalf("convert rule: %v", err)
		}

		res.Rules[i] = rule
	}

	return &res, nil
}

// GetRule implements spell.Rules.
func (a *Application) GetRule(
	ctx context.Context, req *spell.GetRuleRequest,
) (*spell.GetRuleResponse, error) {
	_, err := requireWriteScope(ctx)
	if err != nil {
		return nil, err
	}

	if req.Id == 0 {
		return nil, rpc.RequiredArgument("id")
	}

	row, err := a.q.GetRule(ctx, req.Id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, rpc.NotFound("rule does not exist")
	} else if err != nil {
		return nil, rpc.Internalf("read from database: %w", err)
	}

	rule, err := ruleToRPC(row)
	if err != nil {
		return nil, rpc.Internalf("convert rule: %v", err)
	}

	return &spell.GetRuleResponse{Rule: rule}, nil
}

// SetRule implements spell.Rules. A zero id creates a new rule; a non-zero id
// updates the existing rule, which must belong to the language the request
// names: an update never moves a rule to another language.
func (a *Application) SetRule(
	ctx context.Context, req *spell.SetRuleRequest,
) (_ *spell.SetRuleResponse, outErr error) {
	auth, err := requireWriteScope(ctx)
	if err != nil {
		return nil, err
	}

	if req.Rule == nil {
		return nil, rpc.RequiredArgument("rule")
	}

	language, err := a.writeLanguage("rule.language", req.Rule.Language)
	if err != nil {
		return nil, err
	}

	if req.Rule.Name == "" {
		return nil, rpc.RequiredArgument("rule.name")
	}

	status, err := entryStatusArgument("rule.status", req.Rule.Status)
	if err != nil {
		return nil, err
	}

	if req.Rule.Pattern == "" {
		return nil, rpc.RequiredArgument("rule.pattern")
	}

	level, err := entryLevelFromRPC(req.Rule.Level)
	if err != nil {
		return nil, err
	}

	// Validate the pattern up front so a broken rule can't be stored.
	_, err = compileRule(RuleDef{Pattern: req.Rule.Pattern})
	if err != nil {
		return nil, rpc.InvalidArgument("rule.pattern", err.Error())
	}

	tx, err := a.db.Begin(ctx)
	if err != nil {
		return nil, rpc.Internalf("start transaction: %w", err)
	}

	defer pg.Rollback(tx, &outErr)

	q := a.q.WithTx(tx)
	now := pgtype.Timestamptz{Time: time.Now(), Valid: true}
	data := ruleDataFromRPC(req.Rule)

	id := req.Rule.Id

	if id == 0 {
		id, err = q.InsertRule(ctx, postgres.InsertRuleParams{
			Language:    language,
			Name:        req.Rule.Name,
			Status:      status,
			Description: req.Rule.Description,
			Level:       level,
			Pattern:     req.Rule.Pattern,
			Replacement: req.Rule.Replacement,
			Data:        data,
			Updated:     now,
			UpdatedBy:   auth.Claims.Subject,
		})
		if err != nil {
			return nil, rpc.Internalf("write to database: %w", err)
		}
	} else {
		stored, err := q.UpdateRule(ctx, postgres.UpdateRuleParams{
			ID:          id,
			Name:        req.Rule.Name,
			Status:      status,
			Description: req.Rule.Description,
			Level:       level,
			Pattern:     req.Rule.Pattern,
			Replacement: req.Rule.Replacement,
			Data:        data,
			Updated:     now,
			UpdatedBy:   auth.Claims.Subject,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, rpc.NotFound("rule does not exist")
		} else if err != nil {
			return nil, rpc.Internalf("write to database: %w", err)
		}

		// Returning the error rolls the update back.
		if stored != language {
			return nil, rpc.InvalidArgumentf("rule.language",
				"rule %d belongs to %q, not %q", id, stored, language)
		}
	}

	err = a.recordChange(ctx, q, tx,
		language, strconv.FormatInt(id, 10), false, eventKindRule)
	if err != nil {
		return nil, rpc.Internalf("record rule change: %w", err)
	}

	err = tx.Commit(ctx)
	if err != nil {
		return nil, rpc.Internalf("commit changes: %w", err)
	}

	return &spell.SetRuleResponse{Id: id}, nil
}

// SetRuleStatus implements spell.Rules.
func (a *Application) SetRuleStatus(
	ctx context.Context, req *spell.SetRuleStatusRequest,
) (_ *spell.SetRuleStatusResponse, outErr error) {
	auth, err := requireWriteScope(ctx)
	if err != nil {
		return nil, err
	}

	if req.Id == 0 {
		return nil, rpc.RequiredArgument("id")
	}

	status, err := entryStatusArgument("status", req.Status)
	if err != nil {
		return nil, err
	}

	tx, err := a.db.Begin(ctx)
	if err != nil {
		return nil, rpc.Internalf("start transaction: %w", err)
	}

	defer pg.Rollback(tx, &outErr)

	q := a.q.WithTx(tx)

	language, err := q.SetRuleStatus(ctx, postgres.SetRuleStatusParams{
		ID:        req.Id,
		Status:    status,
		Updated:   pgtype.Timestamptz{Time: time.Now(), Valid: true},
		UpdatedBy: auth.Claims.Subject,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, rpc.NotFound("rule does not exist")
	} else if err != nil {
		return nil, rpc.Internalf("write to database: %w", err)
	}

	err = a.recordChange(ctx, q, tx,
		language, strconv.FormatInt(req.Id, 10), false, eventKindRule)
	if err != nil {
		return nil, rpc.Internalf("record rule change: %w", err)
	}

	err = tx.Commit(ctx)
	if err != nil {
		return nil, rpc.Internalf("commit changes: %w", err)
	}

	return &spell.SetRuleStatusResponse{}, nil
}

// DeleteRule implements spell.Rules.
func (a *Application) DeleteRule(
	ctx context.Context, req *spell.DeleteRuleRequest,
) (_ *spell.DeleteRuleResponse, outErr error) {
	_, err := requireWriteScope(ctx)
	if err != nil {
		return nil, err
	}

	if req.Id == 0 {
		return nil, rpc.RequiredArgument("id")
	}

	tx, err := a.db.Begin(ctx)
	if err != nil {
		return nil, rpc.Internalf("start transaction: %w", err)
	}

	defer pg.Rollback(tx, &outErr)

	q := a.q.WithTx(tx)

	language, err := q.DeleteRule(ctx, req.Id)
	if errors.Is(err, pgx.ErrNoRows) {
		// Nothing to delete — treat as a no-op success.
		if err := tx.Commit(ctx); err != nil {
			return nil, rpc.Internalf("commit changes: %w", err)
		}

		return &spell.DeleteRuleResponse{}, nil
	} else if err != nil {
		return nil, rpc.Internalf("write to database: %w", err)
	}

	err = a.recordChange(ctx, q, tx,
		language, strconv.FormatInt(req.Id, 10), true, eventKindRule)
	if err != nil {
		return nil, rpc.Internalf("record rule change: %w", err)
	}

	err = tx.Commit(ctx)
	if err != nil {
		return nil, rpc.Internalf("commit changes: %w", err)
	}

	return &spell.DeleteRuleResponse{}, nil
}
