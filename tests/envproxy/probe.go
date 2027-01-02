// A standard TLS client for the isolated, offline credential injection fixture.
package main

import (
	"fmt"
	"net/http"
	"os"
	"time"
)

func main() {
	req, err := http.NewRequest(http.MethodGet, os.Getenv("SERVICE_URL")+"/tasks/local123", nil)
	if err != nil {
		panic(err)
	}
	req.Header.Set("Authorization", "Bearer "+os.Getenv("CUSTOM_API_KEY"))
	client := &http.Client{Timeout: 5 * time.Second}
	res, err := client.Do(req)
	if err != nil {
		panic(err)
	}
	defer res.Body.Close()
	fmt.Println("Go net/http", res.StatusCode)
	if res.StatusCode != http.StatusOK {
		os.Exit(1)
	}
}
