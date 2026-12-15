package main

import (
	"flag"
	"fmt"
	"os"

	"client/handlers"
	"client/services"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	client := services.NewClient()
	command := os.Args[1]
	args := os.Args[2:]

	switch command {
	case "health":
		handlers.RunHealth(client)
	case "create":
		handlers.RunCreatePayment(client, args)
	case "create-with-merchant":
		handlers.RunCreatePaymentWithMerchant(client, args)
	case "get":
		handlers.RunGetPayment(client, args)
	case "webhook":
		handlers.RunWebhookListener(client, args)
	case "merchant":
		// Parse port flag for merchant command
		merchantCmd := flag.NewFlagSet("merchant", flag.ExitOnError)
		port := merchantCmd.String("port", "8081", "Port for merchant server")
		merchantCmd.Parse(args)
		handlers.RunMerchantServer(client, []string{*port})
	default:
		fmt.Fprintf(os.Stderr, "Unknown command: %s\n", command)
		printUsage()
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Println("Payment Client")
	fmt.Println("Usage:")
	fmt.Println("  client health                              - Check server health")
	fmt.Println("  client create <amount> <currency> <ref> <callback_url>  - Create payment")
	fmt.Println("  client create-with-merchant <amount> <currency> <ref> <callback_url>  - Start merchant + create payment")
	fmt.Println("  client get <payment_id>                    - Get payment status")
	fmt.Println("  client webhook <port>                      - Start webhook listener")
	fmt.Println("  client merchant --port <port>              - Start merchant server on specified port")
}