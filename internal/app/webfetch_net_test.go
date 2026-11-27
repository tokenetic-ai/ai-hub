package app

import (
	"fmt"
	"net/http"
)

func htmlPage(title, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, "<!doctype html><html><head><title>%s</title></head><body><article><h1>%s</h1>%s</article></body></html>", title, title, body)
	}
}

const articleBody = "<p>The MI50 is a data-centre GPU with 32 GB of HBM2 memory and no matrix cores, launched in 2018 for compute work.</p>" +
	"<p>It runs llama.cpp through ROCm, where q8_0 and Q4 quantizations work well and bf16 does not, because the card lacks the instructions for it.</p>" +
	"<p>Five of them in one server hold several chat models at once, with one card left for the image and voice models of the service.</p>"
