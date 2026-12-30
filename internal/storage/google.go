package storage

import (
	"context"

	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

const acceptEncoding = "Accept-Encoding"

// signForGoogle leaves Accept-Encoding out of a request's signature.
// The SDK signs it, but Google's front end changes it before Cloud Storage
// checks the signature, which then refuses every request with
// SignatureDoesNotMatch. No store needs it signed.
// Nor the headers in which the SDK counts its tries, which iceberg-go found
// refused too.
func signForGoogle(stack *middleware.Stack) error {
	if _, ok := stack.Finalize.Get("Signing"); !ok {
		return nil // a signed URL, which has no such header
	}
	type kept struct{}
	if err := stack.Finalize.Insert(middleware.FinalizeMiddlewareFunc("TakeAcceptEncoding",
		func(ctx context.Context, in middleware.FinalizeInput, next middleware.FinalizeHandler) (middleware.FinalizeOutput, middleware.Metadata, error) {
			if req, ok := in.Request.(*smithyhttp.Request); ok {
				ctx = middleware.WithStackValue(ctx, kept{}, req.Header.Get(acceptEncoding))
				for _, h := range []string{acceptEncoding, "Amz-Sdk-Invocation-Id", "Amz-Sdk-Request"} {
					req.Header.Del(h)
				}
			}
			return next.HandleFinalize(ctx, in)
		}), "Signing", middleware.Before); err != nil {
		return err
	}
	return stack.Finalize.Insert(middleware.FinalizeMiddlewareFunc("GiveAcceptEncodingBack",
		func(ctx context.Context, in middleware.FinalizeInput, next middleware.FinalizeHandler) (middleware.FinalizeOutput, middleware.Metadata, error) {
			// Without one, Go's client asks for gzip and changes what it gets.
			if v, _ := middleware.GetStackValue(ctx, kept{}).(string); v != "" {
				if req, ok := in.Request.(*smithyhttp.Request); ok {
					req.Header.Set(acceptEncoding, v)
				}
			}
			return next.HandleFinalize(ctx, in)
		}), "Signing", middleware.After)
}
