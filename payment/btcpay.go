package payment

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html/template"
	"log"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dys2p/eco/httputil"
	"github.com/dys2p/eco/lang"
	"github.com/dys2p/go-btcpay"
	"golang.org/x/sync/singleflight"
)

func init() {
	log.Println(`Don't forget to set up the BTCPay webhook for your store: URL: "/payment/btcpay/webhook", events: "Invoice - Received Payment", "Invoice - Is Settled", "Invoice - Payment Settled"`)
}

var btcpayTmpl = template.Must(template.ParseFS(htmlfiles, "btcpay.html"))

type btcpayTmplData struct {
	lang.Lang
	DefaultLanguage string
	OfferOnion      bool
	PurchaseID      string
	PaymentKey      string
	RedirectURL     string
	Status          bool
}

type createdInvoice struct {
	ID   string
	Time int64
}

var (
	invoiceCreation = new(singleflight.Group)
	lastInvoice     = make(map[string]createdInvoice)
	lastInvoiceLock sync.Mutex
)

type BTCPay struct {
	Store     btcpay.Store
	Purchases PurchaseRepo

	ErrCreateInvoice func(err error) http.Handler // should write an error message or error template to the ResponseWriter
	ErrWebhook       func(err error)
	GetStatus        func() []btcpay.StatusItem
}

func (BTCPay) Authenticates() bool {
	return false
}

func (b BTCPay) Handler() http.Handler {
	var mux = http.NewServeMux()
	mux.Handle("POST /payment/btcpay/create-invoice", httputil.HandlerFunc(b.createInvoice))
	mux.Handle("GET  /payment/btcpay/redirect", httputil.HandlerFunc(b.redirect)) // after payment
	mux.Handle("GET  /payment/btcpay/status", httputil.HandlerFunc(b.status))
	mux.Handle("POST /payment/btcpay/webhook", http.HandlerFunc(b.webhook))
	return mux
}

func (BTCPay) ID() string {
	return "btcpay"
}

func (BTCPay) Name(l lang.Lang) string {
	return l.Tr("Monero or Bitcoin")
}

func (b BTCPay) PayHTML(offerOnion bool, purchaseID, paymentKey, redirectURL string, l lang.Lang) (template.HTML, error) {
	buf := &bytes.Buffer{}
	err := btcpayTmpl.Execute(buf, btcpayTmplData{
		Lang:            l,
		DefaultLanguage: l.Prefix,
		OfferOnion:      offerOnion && b.Store.HostOnion != "",
		PurchaseID:      purchaseID,
		PaymentKey:      paymentKey,
		RedirectURL:     redirectURL,
		Status:          b.GetStatus != nil,
	})
	return template.HTML(buf.String()), err
}

func (BTCPay) VerifiesAdult() bool {
	return false
}

func (b BTCPay) createInvoice(w http.ResponseWriter, r *http.Request) http.Handler {
	if b.ErrCreateInvoice == nil {
		b.ErrCreateInvoice = func(err error) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				log.Printf("error creating btcpay invoice: %v", err)
				w.Write([]byte("Error creating BTCPay invoice. We have been notified and will fix it soon. Sorry for the inconvenience."))
			})
		}
	}

	defaultLanguage := r.PostFormValue("default-language")
	purchaseID := r.PostFormValue("purchase-id")
	paymentKey := r.PostFormValue("payment-key")
	redirectURL := r.PostFormValue("redirect-url")
	useOnion := r.PostFormValue("onion") != "" && b.Store.HostOnion != ""

	http.SetCookie(w, &http.Cookie{
		Name:     "payment-btcpay-redirect-url",
		Value:    redirectURL,
		Expires:  time.Now().Add(4 * time.Hour),
		HttpOnly: true, // no javascript
		SameSite: http.SameSiteStrictMode,
	})

	// singleflight key should contain PurchaseDueCents arguments
	invoiceID, err, _ := invoiceCreation.Do(purchaseID+":"+paymentKey, func() (any, error) {

		// use existing invoice if it is younger than 15 minutes
		lastInvoiceLock.Lock()
		last, ok := lastInvoice[purchaseID+":"+paymentKey]
		lastInvoiceLock.Unlock()
		if ok && time.Now().Unix()-last.Time < 15*60 {
			return last.ID, nil
		}

		dueCents, err := b.Purchases.PurchaseDueCents(purchaseID, paymentKey)
		if err != nil {
			return "", err
		}

		invoiceRequest := &btcpay.InvoiceRequest{
			Amount:   float64(dueCents) / 100.0,
			Currency: "EUR",
		}
		invoiceRequest.DefaultLanguage = defaultLanguage
		invoiceRequest.OrderID = purchaseID + ":" + paymentKey // reference
		invoiceRequest.RedirectURL = absHost(r) + "/payment/btcpay/redirect"
		invoice, err := b.Store.CreateInvoice(invoiceRequest)
		if err != nil {
			return "", err
		}

		now := time.Now().Unix()
		lastInvoiceLock.Lock()
		lastInvoice[purchaseID+":"+paymentKey] = createdInvoice{
			ID:   invoice.ID,
			Time: now,
		}
		lastInvoiceLock.Unlock()
		return invoice.ID, nil
	})
	if err != nil {
		return b.ErrCreateInvoice(err)
	}

	// check useOnion here, don't bind it into singleflight worker func
	redir, _ := url.JoinPath(b.Store.Host, "i", invoiceID.(string))
	if useOnion {
		redir, _ = url.JoinPath(b.Store.HostOnion, "i", invoiceID.(string))
	}
	return http.RedirectHandler(redir, http.StatusSeeOther)
}

// redirects to purchase (URL stored in cookie) after payment, so we don't have to give the purchase URL to the BTCPay Server
func (b BTCPay) redirect(w http.ResponseWriter, r *http.Request) http.Handler {
	cookie, err := r.Cookie("payment-btcpay-redirect-url")
	if err != nil || cookie.Value == "" {
		return http.RedirectHandler(absHost(r), http.StatusSeeOther)
	}
	return http.RedirectHandler(cookie.Value, http.StatusSeeOther)
}

func (b BTCPay) status(w http.ResponseWriter, r *http.Request) http.Handler {
	if b.GetStatus != nil {
		w.Header().Add("Content-Type", "application/json")
		json.NewEncoder(w).Encode(b.GetStatus())
		return nil
	} else {
		return http.NotFoundHandler()
	}
}

func (b BTCPay) webhook(w http.ResponseWriter, r *http.Request) {
	if b.ErrWebhook == nil {
		b.ErrWebhook = func(err error) {
			log.Printf("error processing btcpay webhook: %v", err)
		}
	}

	event, err := b.Store.ParseInvoiceWebhook(r)
	if err != nil {
		if err != btcpay.ErrWebhookSig { // ignore signature errors, else a random POST requests causes a notification
			b.ErrWebhook(fmt.Errorf("parsing webhook: %w", err))
		}
		return // but always cancel
	}
	purchaseID, paymentKey, _ := strings.Cut(event.InvoiceMetadata.OrderID, ":")

	switch event.Type {
	case btcpay.EventInvoiceProcessing:
		err := b.Purchases.SetPurchaseProcessing(purchaseID, paymentKey)
		if err != nil {
			b.ErrWebhook(fmt.Errorf("setting purchase %s processing: %w", purchaseID, err))
		}
	case btcpay.EventInvoiceSettled:
		err := b.Purchases.SetPurchasePaid(purchaseID, paymentKey, "BTCPay", b.Authenticates(), b.VerifiesAdult())
		if err != nil {
			b.ErrWebhook(fmt.Errorf("setting purchase %s paid: %w", purchaseID, err))
		}
	case btcpay.EventInvoicePaymentSettled:
		amountCrypto, _ := strconv.ParseFloat(event.Payment.Value, 64)
		amountCents := int(math.Round(amountCrypto * event.Rate * 100.0))
		err := b.Purchases.PaymentSettled(purchaseID, paymentKey, "BTCPay", b.Authenticates(), b.VerifiesAdult(), event.Payment.ID, amountCents, event.AfterExpiration)
		if err != nil {
			b.ErrWebhook(fmt.Errorf("setting purchase %s payment %s of %d: %w", purchaseID, event.Payment.ID, amountCents, err))
		}
	default:
		b.ErrWebhook(fmt.Errorf("unknown event type: %s", event.Type))
	}
}

// absHost returns the scheme and host part of an HTTP request. It uses a heuristic for the scheme.
//
// If you use nginx as a reverse proxy, make sure you have set "proxy_set_header Host $host;" besides proxy_pass in your configuration.
func absHost(r *http.Request) string {
	var proto = "https"
	if strings.HasPrefix(r.Host, "127.0.") || strings.HasPrefix(r.Host, "[::1]") || strings.HasSuffix(r.Host, ".onion") { // if running locally or through TOR
		proto = "http"
	}
	return fmt.Sprintf("%s://%s", proto, r.Host)
}
