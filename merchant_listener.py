#!/usr/bin/env python3
"""
Simple webhook listener for testing Chapa webhooks
"""
import hmac
import hashlib
import json
import sys
from http.server import HTTPServer, BaseHTTPRequestHandler

WEBHOOK_SECRET = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

class WebhookHandler(BaseHTTPRequestHandler):
    def do_POST(self):
        if self.path != "/webhook":
            self.send_response(404)
            self.end_headers()
            return
            
        content_length = int(self.headers.get('Content-Length', 0))
        body = self.rfile.read(content_length)
        
        event_id = self.headers.get("X-Chapa-Event-ID", "")
        timestamp = self.headers.get("X-Chapa-Timestamp", "")
        signature = self.headers.get("X-Chapa-Signature", "")
        
        signed_value = timestamp + "." + body.decode('utf-8')
        mac = hmac.new(WEBHOOK_SECRET.encode(), signed_value.encode(), hashlib.sha256)
        expected_sig = "v1=" + mac.hexdigest()
        
        valid = hmac.compare_digest(signature, expected_sig)
        
        print("\n=== WEBHOOK RECEIVED ===")
        print(f"Event ID: {event_id}")
        print(f"Timestamp: {timestamp}")
        print(f"Signature: {signature}")
        print(f"Valid: {valid}")
        print(f"Payload: {json.dumps(json.loads(body), indent=2)}")
        
        if valid:
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(b'{"received":true}')
        else:
            self.send_response(401)
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(b'{"received":false}')
    
    def do_GET(self):
        if self.path == "/health":
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(b'{"status":"ok","service":"merchant"}')
        else:
            self.send_response(404)
            self.end_headers()
    
    def log_message(self, format, *args):
        pass

if __name__ == "__main__":
    server = HTTPServer(("0.0.0.0", 8081), WebhookHandler)
    print("Starting merchant webhook listener on http://0.0.0.0:8081")
    print("Webhook endpoint: http://localhost:8081/webhook")
    print("Health endpoint: http://localhost:8081/health")
    server.serve_forever()