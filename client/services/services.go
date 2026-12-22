package services

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"time"

	"client/models"
	"client/routes"
	"handler"
)

const (
	ServerURL = "http://localhost:8080"
)

var WebhookSecret = os.Getenv("WEBHOOK_SECRET")

type Client struct {
	httpClient *http.Client
	apiToken   string
}

func NewClient() *Client {
	apiToken := os.Getenv("CHAPA_API_TOKEN")
	if apiToken == "" {
		apiToken = "chapa_test_token_12345" // Default for testing
	}
	if os.Getenv("WEBHOOK_SECRET") == "" {
		fmt.Println("WARNING: WEBHOOK_SECRET is not set - incoming webhook signatures will not validate")
	}
	return &Client{
		httpClient: &http.Client{Timeout: 10 * time.Second},
		apiToken:   apiToken,
	}
}

func (c *Client) Health() error {
	resp, err := c.httpClient.Get(ServerURL + "/health")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	fmt.Printf("Health: %s\n", string(body))
	return nil
}

func (c *Client) CreatePayment(amount int64, currency, clientRef, callbackURL string) (*models.PaymentResponse, error) {
	// Use shared validation
	if err := handler.ValidatePaymentRequest(amount, currency, clientRef, callbackURL); err != nil {
		return nil, err
	}

	req := models.PaymentRequest{
		Amount:          amount,
		Currency:        currency,
		ClientReference: clientRef,
		CallbackURL:     callbackURL,
	}

	body, _ := json.Marshal(req)
	httpReq, _ := http.NewRequest("POST", ServerURL+"/api/v1/payments", bytes.NewReader(body))
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+c.apiToken)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)
	var paymentResp models.PaymentResponse
	json.Unmarshal(respBody, &paymentResp)

	return &paymentResp, nil
}

func (c *Client) GetPayment(paymentID string) (*models.Payment, error) {
	httpReq, _ := http.NewRequest("GET", ServerURL+"/api/v1/payments/"+paymentID, nil)
	httpReq.Header.Set("Authorization", "Bearer "+c.apiToken)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == 404 {
		return nil, fmt.Errorf("payment not found")
	}

	var info models.Payment
	json.Unmarshal(body, &info)
	return &info, nil
}

func (c *Client) StartWebhookListener(port string) {
	http.HandleFunc("/webhook", c.WebhookHandler)
	addr := ":" + port
	fmt.Printf("Starting webhook listener on %s/webhook\n", addr)
	log.Fatal(http.ListenAndServe(addr, nil))
}

func (c *Client) StartMerchantServer() {
	mux := routes.NewMerchantRouter(func(w http.ResponseWriter, r *http.Request) {
		c.WebhookHandler(w, r)
	})
	addr := ":8081"
	fmt.Printf("Starting merchant server on %s\n", addr)
	log.Fatal(http.ListenAndServe(addr, mux))
}

func (c *Client) StartMerchantServerOnPort(port string) {
	mux := routes.NewMerchantRouter(func(w http.ResponseWriter, r *http.Request) {
		c.WebhookHandler(w, r)
	})
	addr := ":" + port
	fmt.Printf("Starting merchant server on %s\n", addr)
	log.Fatal(http.ListenAndServe(addr, mux))
}

func (c *Client) StartMerchantServerBackground() {
	mux := routes.NewMerchantRouter(func(w http.ResponseWriter, r *http.Request) {
		c.WebhookHandler(w, r)
	})
	addr := ":8081"
	fmt.Printf("Starting merchant server on %s (background)\n", addr)
	go func() {
		if err := http.ListenAndServe(addr, mux); err != nil {
			log.Printf("Merchant server error: %v", err)
		}
	}()
	// Give server time to start
	time.Sleep(100 * time.Millisecond)
}

func (c *Client) WebhookHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "Read error", http.StatusBadRequest)
		return
	}

	webhookID := r.Header.Get("X-Chapa-Event-ID")
	timestamp := r.Header.Get("X-Chapa-Timestamp")
	signature := r.Header.Get("X-Chapa-Signature")

	signedValue := timestamp + "." + string(body)
	mac := hmac.New(sha256.New, []byte(WebhookSecret))
	mac.Write([]byte(signedValue))
	expectedSig := "v1=" + hex.EncodeToString(mac.Sum(nil))

	valid := subtle.ConstantTimeCompare([]byte(signature), []byte(expectedSig)) == 1

	fmt.Println("\n=== WEBHOOK RECEIVED ===")
	fmt.Printf("Event ID: %s\n", webhookID)
	fmt.Printf("Timestamp: %s\n", timestamp)
	fmt.Printf("Signature valid: %v\n", valid)
	fmt.Printf("Payload:\n%s\n", prettyJSON(body))

	if valid {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"received":true}`))
	} else {
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"received":false}`))
	}
}

func prettyJSON(data []byte) string {
	var pretty bytes.Buffer
	json.Indent(&pretty, data, "", "  ")
	return pretty.String()
}