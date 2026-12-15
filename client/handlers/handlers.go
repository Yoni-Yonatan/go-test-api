package handlers

import (
	"fmt"
	"os"
	"strconv"

	"client/services"
)

func RunHealth(client *services.Client) {
	if err := client.Health(); err != nil {
		fmt.Fprintf(os.Stderr, "Health check failed: %v\n", err)
		os.Exit(1)
	}
}

func RunCreatePayment(client *services.Client, args []string) {
	if len(args) < 4 {
		fmt.Fprintln(os.Stderr, "Usage: client create <amount> <currency> <client_reference> <callback_url>")
		os.Exit(1)
	}

	amount, err := strconv.ParseInt(args[0], 10, 64)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Invalid amount: %v\n", err)
		os.Exit(1)
	}

	resp, err := client.CreatePayment(amount, args[1], args[2], args[3])
	if err != nil {
		fmt.Fprintf(os.Stderr, "Create payment failed: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("Payment created:\n")
	fmt.Printf("  Payment ID: %s\n", resp.PaymentID)
	fmt.Printf("  Request ID: %s\n", resp.RequestID)
	fmt.Printf("  Status: %s\n", resp.Status)
	fmt.Printf("  Message: %s\n", resp.Message)
}

func RunGetPayment(client *services.Client, args []string) {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "Usage: client get <payment_id>")
		os.Exit(1)
	}

	payment, err := client.GetPayment(args[0])
	if err != nil {
		fmt.Fprintf(os.Stderr, "Get payment failed: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("Payment:\n")
	fmt.Printf("  ID: %s\n", payment.ID)
	fmt.Printf("  Request ID: %s\n", payment.RequestID)
	fmt.Printf("  Client Reference: %s\n", payment.ClientReference)
	fmt.Printf("  Amount: %d\n", payment.Amount)
	fmt.Printf("  Currency: %s\n", payment.Currency)
	fmt.Printf("  Callback URL: %s\n", payment.CallbackURL)
	fmt.Printf("  Status: %s\n", payment.Status)
	fmt.Printf("  Created At: %s\n", payment.CreatedAt.Format("2006-01-02T15:04:05Z07:00"))
}

func RunWebhookListener(client *services.Client, args []string) {
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "Usage: client webhook <port>")
		os.Exit(1)
	}
	client.StartWebhookListener(args[0])
}

func RunMerchantServer(client *services.Client, args []string) {
	port := "8081"
	if len(args) > 0 {
		port = args[0]
	}
	client.StartMerchantServerOnPort(port)
}

func RunCreatePaymentWithMerchant(client *services.Client, args []string) {
	// Start merchant server in background first
	client.StartMerchantServerBackground()
	
	// Then create payment
	RunCreatePayment(client, args)
}