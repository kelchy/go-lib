package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/kelchy/go-lib/common"
	"github.com/urfave/negroni"
)

func (rtr *Router) catchall(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t1 := time.Now()
		w2 := negroni.NewResponseWriter(w)
		observed := !contains(rtr.logSkipPath, r.URL.Path)
		ctx := r.Context()
		var span common.Span = common.NoopSpan{}
		if observed {
			ctx, span = rtr.startSpan(r)
			r = r.WithContext(ctx)
		}
		// defer is first in last out, this will run if in case any
		// uncaught panic happens within the api logic, except if
		// it happens within another go routine created within
		defer func() {
			rc := recover()
			diff := float64(time.Since(t1).Microseconds()) / 1000
			diffStr := fmt.Sprintf("%f", diff)
			var panicErr error
			if rc != nil {
				panicErr, _ = rc.(error)
				if panicErr == nil {
					panicErr = fmt.Errorf("%v", rc)
				}
				rtr.log.Error("HTTPS_MW", errors.New("Uncaught Exception: "+panicErr.Error()))
				// build generic 500 error
				jsonBody, _ := json.Marshal(map[string]string{
					"error": "There was an internal server error",
				})
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write(jsonBody)
			} else if rtr.logRequest && observed {
				msg, _ := json.Marshal(map[string]string{
					"method": r.Method,
					"status": strconv.Itoa(w2.Status()),
					"src":    r.RemoteAddr,
					"ms":     diffStr,
				})
				rtr.log.Out(r.URL.Path, string(msg))
			}
			if observed {
				status := w2.Status()
				if panicErr != nil {
					status = http.StatusInternalServerError
				}
				rtr.finishSpan(ctx, span, r, status, diff/1000, panicErr)
			}
		}()
		next.ServeHTTP(w2, r)
	})
}

func contains(s []string, str string) bool {
	for _, v := range s {
		if v == str {
			return true
		}
	}

	return false
}
