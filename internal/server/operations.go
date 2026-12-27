package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/ogen-go/ogen/ogenerrors"

	"github.com/savid/git-broker/api/rest"
	"github.com/savid/git-broker/internal/broker"
	"github.com/savid/git-broker/internal/visible"
	"github.com/savid/git-broker/pkg/policy"
)

// operations implements the ogen-generated operations. Adding an operation
// to api/openapi.yaml and running `make generate` fails the build until its
// method is added here.
type operations struct {
	Config
	log      *slog.Logger
	shutdown <-chan struct{}
}

var (
	_ rest.Handler         = (*operations)(nil)
	_ rest.SecurityHandler = (*operations)(nil)
)

// convert turns one of git-broker's types into its generated twin, or back.
// They share their JSON, and the generated side checks it against the spec.
func convert[T any](from any) (*T, error) {
	b, err := json.Marshal(from)
	if err != nil {
		return nil, fmt.Errorf("convert: %w", err)
	}

	into := new(T)
	if err = json.Unmarshal(b, into); err != nil {
		return nil, fmt.Errorf("convert to %T: %w", into, err)
	}

	return into, nil
}

// present is convert for what others wrote: approvals, the log, limits and
// sessions. Nothing in it can hide from whoever reads it on a terminal. What
// is stored, compared and passed on stays as it came.
func present[T any](from any) (*T, error) {
	raw, err := convert[any](from)
	if err != nil {
		return nil, err
	}

	return convert[T](readable("", *raw))
}

// readable returns v with every string in it made visible. name is the field
// that holds v.
func readable(name string, v any) any {
	switch v := v.(type) {
	case string:
		if name == "body" { // a commit message has more than one line
			return visible.Text(v)
		}

		return visible.Line(v)
	case []any:
		for i := range v {
			v[i] = readable(name, v[i])
		}
	case map[string]any:
		for key := range v {
			v[key] = readable(key, v[key])
		}
	}

	return v
}

func (a *operations) GetHealth(context.Context) (*rest.Health, error) {
	return &rest.Health{Status: rest.HealthStatusOk, Version: a.Version, At: a.Now().UTC()}, nil
}

func (a *operations) ListApprovals(ctx context.Context, params rest.ListApprovalsParams) (*rest.ListApprovalsOK, error) {
	list, err := a.Broker.Approvals(ctx, broker.Status(params.Status.Value), params.Limit.Value)
	if err != nil {
		return nil, err
	}

	return present[rest.ListApprovalsOK](map[string]any{"approvals": list})
}

func (a *operations) GetApproval(ctx context.Context, params rest.GetApprovalParams) (*rest.Approval, error) {
	found, err := a.Broker.Approval(ctx, params.ID)
	if err != nil {
		return nil, err
	}

	out, err := present[rest.Approval](found)
	if err == nil && found.Diff != "" {
		out.Diff = rest.NewOptString(visible.Text(found.Diff))
	}

	return out, err
}

func (a *operations) AnswerApproval(ctx context.Context, req *rest.Answer, params rest.AnswerApprovalParams) (*rest.Approval, error) {
	last, err := duration(req.For)
	if err != nil {
		return nil, err
	}

	answered, err := a.Broker.AnswerApproval(ctx, callerOf(ctx).Name, params.ID, broker.Answer{Allow: req.Decision == rest.AnswerDecisionAllow, For: last})
	if err != nil {
		return nil, err
	}

	return present[rest.Approval](answered)
}

func (a *operations) RevokeApproval(ctx context.Context, params rest.RevokeApprovalParams) error {
	return a.Broker.RevokeApproval(ctx, callerOf(ctx).Name, params.ID)
}

// account adds what the broker does not keep.
func (a *operations) account(from broker.Account) (*rest.Account, error) {
	// One missing key must not hide the other accounts.
	key, err := a.Signer.Public(from.Name)
	if err != nil {
		a.log.Error("account has no signing key", "account", from.Name, "error", err)
	}

	if from.Grants == nil {
		from.Grants = []policy.Grant{}
	}

	return convert[rest.Account](struct {
		broker.Account
		Session    string `json:"session"`
		SigningKey string `json:"signingKey"`
	}{from, from.Session.String(), key})
}

func (a *operations) ListAccounts(ctx context.Context) (*rest.ListAccountsOK, error) {
	list, err := a.Broker.Accounts(ctx)
	if err != nil {
		return nil, err
	}

	out := &rest.ListAccountsOK{Accounts: []rest.Account{}}

	for _, found := range list {
		one, convErr := a.account(found)
		if convErr != nil {
			return nil, convErr
		}

		out.Accounts = append(out.Accounts, *one)
	}

	return out, nil
}

func (a *operations) GetAccount(ctx context.Context, params rest.GetAccountParams) (*rest.Account, error) {
	found, err := a.Broker.Account(ctx, params.Name)
	if err != nil {
		return nil, err
	}

	return a.account(found)
}

func (a *operations) CreateAccount(ctx context.Context, req *rest.NewAccount) (*rest.CreatedAccount, error) {
	account, err := settings(req.Name, req.Session, req.Machines, req.Grants)
	if err != nil {
		return nil, err
	}

	created, login, err := a.Broker.CreateAccount(ctx, callerOf(ctx).Name, account)
	if err != nil {
		return nil, err
	}

	// Without its key the answer fails, and the login in it would be lost.
	if err = a.Signer.Create(created.Name); err != nil {
		return nil, errors.Join(err, a.Broker.DeleteAccount(ctx, callerOf(ctx).Name, created.Name))
	}

	out, err := a.account(created)
	if err != nil {
		return nil, err
	}

	return &rest.CreatedAccount{Account: *out, Login: login}, nil
}

func (a *operations) UpdateAccount(ctx context.Context, req *rest.AccountSettings, params rest.UpdateAccountParams) (*rest.Account, error) {
	account, err := settings(params.Name, req.Session, req.Machines, req.Grants)
	if err != nil {
		return nil, err
	}

	if account, err = a.Broker.UpdateAccount(ctx, callerOf(ctx).Name, account); err != nil {
		return nil, err
	}

	return a.account(account)
}

func settings(name string, session rest.SessionLength, machines rest.OptMachines, grants []rest.Grant) (broker.Account, error) {
	account := broker.Account{Name: name, Machines: int(machines.Or(1))}

	var err error
	if account.Session, err = time.ParseDuration(string(session)); err != nil {
		return account, fmt.Errorf("%w: session: %w", broker.ErrInvalid, err)
	}

	list, err := convert[[]policy.Grant](grants)
	if err != nil {
		return account, err
	}

	account.Grants = *list

	return account, nil
}

func (a *operations) DeleteAccount(ctx context.Context, params rest.DeleteAccountParams) error {
	if err := a.Broker.DeleteAccount(ctx, callerOf(ctx).Name, params.Name); err != nil {
		return err
	}

	return a.Signer.Delete(params.Name)
}

func (a *operations) ReplaceAccountLogin(ctx context.Context, params rest.ReplaceAccountLoginParams) (*rest.ReplaceAccountLoginOK, error) {
	login, err := a.Broker.NewLogin(ctx, callerOf(ctx).Name, params.Name)
	if err != nil {
		return nil, err
	}

	return &rest.ReplaceAccountLoginOK{Login: login}, nil
}

func (a *operations) RevokeAccount(ctx context.Context, req rest.OptReason, params rest.RevokeAccountParams) (*rest.Limit, error) {
	limit, err := a.Broker.RevokeAccount(ctx, callerOf(ctx).Name, params.Name, req.Value.Why.Value)
	if err != nil {
		return nil, err
	}

	return present[rest.Limit](limit)
}

func (a *operations) ListSessions(ctx context.Context) (*rest.ListSessionsOK, error) {
	list, err := a.Broker.Sessions(ctx)
	if err != nil {
		return nil, err
	}

	return present[rest.ListSessionsOK](map[string]any{"sessions": list})
}

func (a *operations) RevokeSession(ctx context.Context, req rest.OptReason, params rest.RevokeSessionParams) (*rest.Limit, error) {
	limit, err := a.Broker.RevokeSession(ctx, callerOf(ctx).Name, params.ID, req.Value.Why.Value)
	if err != nil {
		return nil, err
	}

	return present[rest.Limit](limit)
}

func (a *operations) RevokeToken(ctx context.Context, params rest.RevokeTokenParams) error {
	return a.Broker.RevokeToken(ctx, callerOf(ctx).Name, params.ID)
}

func (a *operations) ListLimits(ctx context.Context) (*rest.ListLimitsOK, error) {
	list, err := a.Broker.Limits(ctx)
	if err != nil {
		return nil, err
	}

	return present[rest.ListLimitsOK](map[string]any{"limits": list})
}

func (a *operations) SetLimit(ctx context.Context, req *rest.NewLimit) (*rest.Limit, error) {
	last, err := duration(req.For)
	if err != nil {
		return nil, err
	}

	limit, err := convert[broker.Limit](req)
	if err != nil {
		return nil, err
	}

	limit.By = callerOf(ctx).Name
	if last > 0 {
		limit.Until = a.Now().Add(last)
	}

	set, err := a.Broker.SetLimit(ctx, *limit)
	if err != nil {
		return nil, err
	}

	return present[rest.Limit](set)
}

func (a *operations) LiftLimit(ctx context.Context, params rest.LiftLimitParams) error {
	return a.Broker.LiftLimit(ctx, callerOf(ctx).Name, params.ID)
}

func duration(d rest.OptDuration) (time.Duration, error) {
	if !d.Set {
		return 0, nil
	}

	last, err := time.ParseDuration(string(d.Value))
	if err != nil || last <= 0 {
		return 0, fmt.Errorf("%w: a duration has to be longer than nothing", broker.ErrInvalid)
	}

	return last, nil
}

// NewError answers a request that was refused or could not be decoded as a 4xx
// problem, and any other error as a 500 problem.
func (a *operations) NewError(ctx context.Context, err error) *rest.ProblemStatusCode {
	for known, code := range map[error]int{
		broker.ErrUnauthenticated: http.StatusUnauthorized,
		errRight:                  http.StatusForbidden,
		broker.ErrNotFound:        http.StatusNotFound,
		broker.ErrConflict:        http.StatusConflict,
		broker.ErrInvalid:         http.StatusBadRequest,
	} {
		if errors.Is(err, known) {
			if code == http.StatusUnauthorized {
				return problem(code, "not a management login that works from this machine")
			}

			return problem(code, plain(err).Error())
		}
	}

	if code := ogenerrors.ErrorCode(err); code < http.StatusInternalServerError {
		return problem(code, err.Error())
	}

	a.log.ErrorContext(ctx, "api handler failed", "error", err)

	return problem(http.StatusInternalServerError, "")
}

// plain drops what ogen adds around an error from HandleLogin.
func plain(err error) error {
	if wrapped, ok := errors.AsType[*ogenerrors.SecurityError](err); ok {
		return wrapped.Err
	}

	return err
}

func problem(status int, detail string) *rest.ProblemStatusCode {
	p := rest.Problem{Title: http.StatusText(status), Status: status}
	if detail != "" {
		p.Detail = rest.NewOptString(detail)
	}

	return &rest.ProblemStatusCode{StatusCode: status, Response: p}
}
