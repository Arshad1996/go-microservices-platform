package orders

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/Arshad1996/go-microservices-platform/internal/platform/apperr"
	"github.com/Arshad1996/go-microservices-platform/internal/platform/httpx"
)

// Handler exposes order use cases over HTTP.
type Handler struct {
	svc *Service
}

// NewHandler builds the HTTP handler.
func NewHandler(svc *Service) *Handler {
	return &Handler{svc: svc}
}

type createItemRequest struct {
	SKU            string `json:"sku"`
	Name           string `json:"name"`
	Quantity       int    `json:"quantity"`
	UnitPriceMinor int64  `json:"unit_price_minor"`
}

type createOrderRequest struct {
	Currency       string              `json:"currency"`
	Items          []createItemRequest `json:"items"`
	IdempotencyKey string              `json:"idempotency_key"`
}

// Create handles POST /api/v1/orders.
func (h *Handler) Create(c *gin.Context) {
	p, ok := httpx.MustPrincipal(c)
	if !ok {
		return
	}

	var req createOrderRequest
	if err := bindJSON(c, &req); err != nil {
		httpx.WriteError(c, err)
		return
	}

	key := req.IdempotencyKey
	if header := c.GetHeader("Idempotency-Key"); header != "" {
		if key != "" && key != header {
			httpx.WriteError(c, apperr.Validation("request validation failed",
				apperr.Detail{Field: "idempotency_key", Issue: "must match the Idempotency-Key header when both are provided"}))
			return
		}
		key = header
	}

	items := make([]CreateItemInput, 0, len(req.Items))
	for _, it := range req.Items {
		items = append(items, CreateItemInput{
			SKU:            it.SKU,
			Name:           it.Name,
			Quantity:       it.Quantity,
			UnitPriceMinor: it.UnitPriceMinor,
		})
	}

	order, replayed, err := h.svc.Create(c.Request.Context(), p.UserID, CreateOrderInput{
		Currency:       req.Currency,
		Items:          items,
		IdempotencyKey: key,
	})
	if err != nil {
		httpx.WriteError(c, err)
		return
	}
	if replayed {
		c.Header("Idempotent-Replayed", "true")
	}
	c.JSON(http.StatusCreated, gin.H{"order": order})
}

// Get handles GET /api/v1/orders/:id.
func (h *Handler) Get(c *gin.Context) {
	p, ok := httpx.MustPrincipal(c)
	if !ok {
		return
	}
	orderID, err := uuid.Parse(c.Param("id"))
	if err != nil {
		httpx.WriteError(c, apperr.Validation("request validation failed",
			apperr.Detail{Field: "id", Issue: "must be a valid order id"}))
		return
	}
	order, err := h.svc.Get(c.Request.Context(), p.UserID, orderID)
	if err != nil {
		httpx.WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"order": order})
}

// List handles GET /api/v1/orders?limit=&cursor=.
func (h *Handler) List(c *gin.Context) {
	p, ok := httpx.MustPrincipal(c)
	if !ok {
		return
	}
	limit := 0
	if raw := c.Query("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			httpx.WriteError(c, apperr.Validation("request validation failed",
				apperr.Detail{Field: "limit", Issue: "must be an integer"}))
			return
		}
		limit = n
	}
	orders, page, err := h.svc.List(c.Request.Context(), p.UserID, limit, c.Query("cursor"))
	if err != nil {
		httpx.WriteError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"orders": orders, "page": page})
}

func bindJSON(c *gin.Context, dst any) error {
	if err := c.ShouldBindJSON(dst); err != nil {
		var maxBytes *http.MaxBytesError
		if errors.As(err, &maxBytes) {
			return apperr.PayloadTooLarge()
		}
		return apperr.BadRequest("request body must be valid JSON")
	}
	return nil
}
