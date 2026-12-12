package v1

import (
	"errors"
	"io"
	"net/http"
	"time"

	"magitrickle/api/utils"
	"magitrickle/api/v1/types"
	"magitrickle/app"
	"magitrickle/models"
	"magitrickle/subscriptions"
	"magitrickle/utils/intID"

	"github.com/go-chi/chi/v5"
)

// GetSubscriptions
//
//	@Summary		Получить список подписок
//	@Description	Возвращает список подписок
//	@Tags			subscriptions
//	@Produce		json
//	@Success		200	{object}	types.SubscriptionsRes
//	@Failure		500	{object}	types.ErrorRes
//	@Router			/api/v1/subscriptions [get]
func (h *Handler) GetSubscriptions(w http.ResponseWriter, r *http.Request) {
	var res types.SubscriptionsRes
	res.Revision = h.app.WithSubscriptions(func(subs []*models.Subscription) {
		res = RespFromSubscriptions(subs)
	})
	utils.WriteJson(w, http.StatusOK, res)
}

// PutSubscriptions
//
//	@Summary		Обновить список подписок
//	@Description	Обновляет список подписок
//	@Tags			subscriptions
//	@Accept			json
//	@Produce		json
//	@Param			save	query		bool					false	"Сохранить изменения в конфигурационный файл"
//	@Param			json	body		types.SubscriptionsReq	true	"Тело запроса"
//	@Success		200		{object}	types.SubscriptionsSavedRes
//	@Failure		400		{object}	types.ErrorRes
//	@Failure		500		{object}	types.ErrorRes
//
// @Param revision query string false "Версия списка из GET"
// @Failure 409 {object} types.ErrorRes
//
//	@Router			/api/v1/subscriptions [put]
func (h *Handler) PutSubscriptions(w http.ResponseWriter, r *http.Request) {
	req, err := utils.ReadJson[types.SubscriptionsReq](r)
	if err != nil {
		utils.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Subscriptions == nil {
		utils.WriteError(w, http.StatusBadRequest, "no subscriptions in request")
		return
	}

	newSubs := make([]*models.Subscription, len(*req.Subscriptions))
	var buildErr error
	var buildErrStatus int
	want := app.SubscriptionRevision{Value: r.URL.Query().Get("revision"), Scoped: len(*req.Subscriptions) > 0}
	edits := make(map[intID.ID]bool)
	revision := h.app.WithSubscriptions(func(subs []*models.Subscription) {
		existingByID := make(map[intID.ID]*models.Subscription, len(subs))
		for _, sub := range subs {
			existingByID[sub.ID] = sub
		}
		for i, subReq := range *req.Subscriptions {
			if subReq.URL == "" {
				buildErr = errors.New("subscription url is required")
				buildErrStatus = http.StatusBadRequest
				return
			}
			var existing *models.Subscription
			if subReq.ID != nil {
				existing = existingByID[*subReq.ID]
			}
			if subReq.RulesRevision == nil {
				want.Scoped = false
			}
			if existing != nil && (subReq.Rules != nil || subReq.LastUpdate != nil || subReq.URL != existing.URL) {
				edits[existing.ID] = true
				if want.Value != "" && subReq.RulesRevision != nil && *subReq.RulesRevision != existing.RulesRevision {
					buildErr, buildErrStatus = app.ErrListChanged, http.StatusConflict
					return
				}
			}
			sub, err := SubscriptionFromReq(subReq, existing)
			if err != nil {
				buildErr = err
				buildErrStatus = http.StatusBadRequest
				return
			}
			newSubs[i] = sub
		}
	})
	if want.Value != "" && !want.Matches(revision) {
		writeListError(w, app.ErrListChanged)
		return
	}
	if buildErr != nil {
		utils.WriteError(w, buildErrStatus, buildErr.Error())
		return
	}
	if err := ensureUniqueSubscriptionIDs(newSubs); err != nil {
		utils.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	want.Value = revision
	revision, err = h.app.ReplaceSubscriptionsIfCurrent(newSubs, want, edits)
	if err != nil {
		writeListError(w, err)
		return
	}
	if !h.saveIfRequested(w, r, true) {
		return
	}
	saved := types.SubscriptionsSavedRes{Status: "ok", Revision: revision, Updated: make(map[int]types.SubscriptionRes)}
	for i, sub := range newSubs {
		sent := (*req.Subscriptions)[i]
		refreshed := sent.RulesRevision != nil && *sent.RulesRevision != sub.RulesRevision
		if refreshed || sent.Rules != nil || sent.ID == nil || *sent.ID != sub.ID {
			saved.Updated[i] = RespFromSubscription(sub, true)
		}
	}
	utils.WriteJson(w, http.StatusOK, saved)
}

func actionRevision(r *http.Request) app.SubscriptionRevision {
	q := r.URL.Query()
	return app.SubscriptionRevision{Value: q.Get("revision"), Scoped: q.Get("scoped") == "true"}
}

// CreateSubscription
//
//	@Summary		Создать подписку
//	@Description	Создает подписку
//	@Tags			subscriptions
//	@Accept			json
//	@Produce		json
//	@Param			save	query		bool					false	"Сохранить изменения в конфигурационный файл"
//	@Param			json	body		types.SubscriptionReq	true	"Тело запроса"
//	@Success		200		{object}	types.SubscriptionCreatedRes
//	@Failure		400		{object}	types.ErrorRes
//	@Failure		409		{object}	types.ErrorRes
//	@Failure		500		{object}	types.ErrorRes
//
// @Param revision query string false "Версия списка из GET"
// @Param scoped query bool false "Клиент проверяет rulesRevision при сохранении правил"
//
//	@Router			/api/v1/subscriptions [post]
func (h *Handler) CreateSubscription(w http.ResponseWriter, r *http.Request) {
	req, err := utils.ReadJson[types.SubscriptionReq](r)
	if err != nil {
		utils.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.URL == "" {
		utils.WriteError(w, http.StatusBadRequest, "subscription url is required")
		return
	}
	sub, err := SubscriptionFromReq(req, nil)
	if err != nil {
		utils.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}
	// The scheduler can update sub as soon as the app accepts it.
	created := RespFromSubscription(sub, true)
	revision, err := h.app.AddSubscriptionIfCurrent(sub, actionRevision(r))
	if err != nil {
		writeListError(w, err)
		return
	}
	if !h.saveIfRequested(w, r, true) {
		return
	}
	utils.WriteJson(w, http.StatusOK, types.SubscriptionCreatedRes{Status: "ok", Revision: revision, Subscription: created})
}

// SyncSubscription
//
//	@Summary		Синхронизировать подписку
//	@Description	Загружает правила по URL и обновляет подписку
//	@Tags			subscriptions
//	@Accept			json
//	@Produce		json
//	@Param			subscriptionID	path		string	true	"ID подписки"
//	@Param			save			query		bool	false	"Сохранить изменения в конфигурационный файл"
//	@Param			json			body		types.SubscriptionSyncReq	false	"Переопределение URL для синхронизации"
//	@Success		200				{object}	map[string]interface{}
//	@Failure		400				{object}	types.ErrorRes
//	@Failure		404				{object}	types.ErrorRes
//	@Failure		502				{object}	types.ErrorRes
//
// @Param revision query string false "Версия списка из GET"
// @Param scoped query bool false "Клиент проверяет rulesRevision при сохранении правил"
// @Failure 409 {object} types.ErrorRes
//
//	@Router			/api/v1/subscriptions/{subscriptionID}/sync [post]
func (h *Handler) SyncSubscription(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "subscriptionID")
	if idStr == "" {
		utils.WriteError(w, http.StatusBadRequest, "subscription id is required")
		return
	}
	id, err := intID.ParseID(idStr)
	if err != nil {
		utils.WriteError(w, http.StatusBadRequest, "invalid subscription id")
		return
	}

	req, err := utils.ReadJson[types.SubscriptionSyncReq](r)
	if err != nil && !errors.Is(err, io.EOF) {
		utils.WriteError(w, http.StatusBadRequest, err.Error())
		return
	}

	target, changed, err := h.app.SyncSubscriptionByIDContext(r.Context(), id, time.Now(), req.URL, actionRevision(r))
	if err != nil {
		switch {
		case errors.Is(err, app.ErrListChanged):
			writeListError(w, err)
		case errors.Is(err, app.ErrSubscriptionNotFound):
			utils.WriteError(w, http.StatusNotFound, err.Error())
		case errors.Is(err, app.ErrSubscriptionInvalid):
			utils.WriteError(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, app.ErrSubscriptionFetch):
			utils.WriteError(w, http.StatusBadGateway, err.Error())
		default:
			utils.WriteError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}

	if changed && !h.saveIfRequested(w, r, true) {
		return
	}

	rulesRes := RespFromSubscriptionRules(target.Rules)
	var rules []types.SubscriptionRuleRes
	if rulesRes.Rules != nil {
		rules = *rulesRes.Rules
	}
	utils.WriteJson(w, http.StatusOK, map[string]interface{}{
		"revision":      target.Revision,
		"rulesRevision": target.RulesRevision,
		"rules":         rules,
		"lastUpdate":    target.LastUpdate,
		"url":           target.URL,
	})
}

// DeleteSubscription
//
//	@Summary		Удалить подписку
//	@Description	Удаляет подписку
//	@Tags			subscriptions
//	@Produce		json
//	@Param			subscriptionID	path		string	true	"ID подписки"
//	@Param			save			query		bool	false	"Сохранить изменения в конфигурационный файл"
//	@Success		200				{object}	map[string]string
//	@Failure		400				{object}	types.ErrorRes
//	@Failure		404				{object}	types.ErrorRes
//	@Failure		500				{object}	types.ErrorRes
//
// @Param revision query string false "Версия списка из GET"
// @Param scoped query bool false "Клиент проверяет rulesRevision при сохранении правил"
// @Failure 409 {object} types.ErrorRes
//
//	@Router			/api/v1/subscriptions/{subscriptionID} [delete]
func (h *Handler) DeleteSubscription(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "subscriptionID")
	if idStr == "" {
		utils.WriteError(w, http.StatusBadRequest, "subscription id is required")
		return
	}
	id, err := intID.ParseID(idStr)
	if err != nil {
		utils.WriteError(w, http.StatusBadRequest, "invalid subscription id")
		return
	}

	revision, err := h.app.RemoveSubscriptionByID(id, actionRevision(r))
	if err != nil {
		writeListError(w, err)
		return
	}
	if !h.saveIfRequested(w, r, true) {
		return
	}
	utils.WriteJson(w, http.StatusOK, map[string]string{"status": "ok", "revision": revision})
}

// GetSubscriptionRules
//
//	@Summary		Получить правила подписки по URL
//	@Description	Загружает правила по URL, без сохранения
//	@Tags			subscriptions
//	@Produce		json
//	@Param			url	query		string	true	"URL подписки"
//	@Success		200	{object}	types.SubscriptionRulesRes
//	@Failure		400	{object}	types.ErrorRes
//	@Failure		502	{object}	types.ErrorRes
//	@Router			/api/v1/subscriptions/rules [get]
func (h *Handler) GetSubscriptionRules(w http.ResponseWriter, r *http.Request) {
	url := r.URL.Query().Get("url")
	if url == "" {
		utils.WriteError(w, http.StatusBadRequest, "subscription url is required")
		return
	}
	list, err := h.app.FetchSubscriptionList(r.Context(), url)
	if err != nil {
		utils.WriteError(w, http.StatusBadGateway, err.Error())
		return
	}
	rules := subscriptions.ParseRules(list)
	if err := subscriptions.ValidateRules(rules); err != nil {
		utils.WriteError(w, http.StatusBadGateway, err.Error())
		return
	}
	utils.WriteJson(w, http.StatusOK, RespFromSubscriptionRules(rules))
}

func ensureUniqueSubscriptionIDs(subs []*models.Subscription) error {
	dup := make(map[[4]byte]struct{})
	for _, sub := range subs {
		if _, exists := dup[sub.ID]; exists || sub.ID.IsZero() {
			for {
				sub.ID = intID.RandomID()
				if _, exists := dup[sub.ID]; !exists {
					break
				}
			}
		}
		dup[sub.ID] = struct{}{}
	}
	return nil
}
