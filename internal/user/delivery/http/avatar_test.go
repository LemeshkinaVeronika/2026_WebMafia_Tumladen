package http

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"testing"
	"time"

	"github.com/webmafia/tumladan/internal/middleware"
	"github.com/webmafia/tumladan/internal/user/dto"
	jwtprovider "github.com/webmafia/tumladan/pkg/jwt"
)

var testAvatarTypes = []string{"image/png", "image/jpeg", "image/gif", "image/webp"}

func TestAvatarEndpointsValidateActualContent(t *testing.T) {
	fixtures := avatarFixtures(t)
	tooWide := image.NewRGBA(image.Rect(0, 0, maxAvatarDimension+1, 1))
	var tooWidePNG bytes.Buffer
	if err := png.Encode(&tooWidePNG, tooWide); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name        string
		filename    string
		claimedType string
		data        []byte
		wantStatus  int
		wantType    string
		wantName    string
	}{
		{"HTML with PNG filename", "avatar.png", "text/html", []byte("<!doctype html><script>alert(1)</script>"), 400, "", ""},
		{"HTML with spoofed PNG MIME", "avatar.png", "image/png", []byte("<html><script>alert(1)</script></html>"), 400, "", ""},
		{"SVG with PNG MIME", "avatar.png", "image/png", []byte(`<svg xmlns="http://www.w3.org/2000/svg" onload="alert(1)"/>`), 400, "", ""},
		{"empty", "avatar.png", "image/png", nil, 400, "", ""},
		{"truncated PNG", "avatar.png", "image/png", fixtures["image/png"][:24], 400, "", ""},
		{"PNG", "avatar.png", "image/png", fixtures["image/png"], 200, "image/png", "avatar.png"},
		{"JPEG", "avatar.jpg", "image/jpeg", fixtures["image/jpeg"], 200, "image/jpeg", "avatar.jpg"},
		{"GIF", "avatar.gif", "image/gif", fixtures["image/gif"], 200, "image/gif", "avatar.gif"},
		{"WebP", "avatar.webp", "image/webp", fixtures["image/webp"], 200, "image/webp", "avatar.webp"},
		{"lossy WebP", "avatar.webp", "image/webp", fixtures["webp-lossy"], 200, "image/webp", "avatar.webp"},
		{"extended WebP", "avatar.webp", "image/webp", fixtures["webp-extended"], 200, "image/webp", "avatar.webp"},
		{"canonical MIME and filename", "avatar.svg", "text/html; charset=utf-8", fixtures["image/png"], 200, "image/png", "avatar.png"},
		{"actual image too large", "avatar.png", "image/png", append(bytes.Clone(fixtures["image/png"]), make([]byte, maxAvatarSize)...), 413, "", ""},
		{"excessive dimensions", "avatar.png", "image/png", tooWidePNG.Bytes(), 400, "", ""},
	}

	for _, endpoint := range []string{"register", "upload"} {
		for _, tt := range tests {
			t.Run(endpoint+"/"+tt.name, func(t *testing.T) {
				svc := &avatarServiceStub{}
				handler := NewHandler(svc, nil, testAvatarTypes)
				request := avatarMultipartRequest(t, tt.filename, tt.claimedType, tt.data)
				recorder := httptest.NewRecorder()
				serveAvatarEndpoint(t, handler, endpoint, recorder, request)

				wantStatus := tt.wantStatus
				if endpoint == "register" && wantStatus == http.StatusOK {
					wantStatus = http.StatusCreated
				}
				if recorder.Code != wantStatus {
					t.Fatalf("status = %d, want %d: %s", recorder.Code, wantStatus, recorder.Body.String())
				}
				if tt.wantType == "" {
					if svc.calls != 0 {
						t.Fatal("invalid image reached service/storage")
					}
					return
				}
				if svc.calls != 1 || svc.contentType != tt.wantType || svc.filename != tt.wantName {
					t.Fatalf("service calls/MIME/filename = %d/%q/%q", svc.calls, svc.contentType, svc.filename)
				}
				if svc.size != int64(len(tt.data)) || !bytes.Equal(svc.data, tt.data) {
					t.Fatal("validated image bytes or actual size changed before storage")
				}
			})
		}
	}
}

func TestAvatarEndpointsLimitRequestBodyAndCleanTemporaryFiles(t *testing.T) {
	for _, endpoint := range []string{"register", "upload"} {
		t.Run(endpoint, func(t *testing.T) {
			tempDir := t.TempDir()
			t.Setenv("TMPDIR", tempDir)
			svc := &avatarServiceStub{}
			handler := NewHandler(svc, nil, testAvatarTypes)
			request := avatarMultipartRequest(t, "avatar.png", "image/png", make([]byte, maxAvatarRequestSize+1))
			// Also enforce the bound on chunked requests without Content-Length.
			request.ContentLength = -1
			recorder := httptest.NewRecorder()
			serveAvatarEndpoint(t, handler, endpoint, recorder, request)
			if recorder.Code != http.StatusRequestEntityTooLarge || svc.calls != 0 {
				t.Fatalf("oversize request: status=%d, service calls=%d", recorder.Code, svc.calls)
			}

			// A small valid image with inert trailing bytes spills to disk during
			// multipart parsing; temporary files must be removed on success too.
			data := append(bytes.Clone(avatarFixtures(t)["image/png"]), make([]byte, maxAvatarFormMemory+1)...)
			request = avatarMultipartRequest(t, "avatar.png", "image/png", data)
			recorder = httptest.NewRecorder()
			serveAvatarEndpoint(t, handler, endpoint, recorder, request)
			if recorder.Code != http.StatusOK && recorder.Code != http.StatusCreated {
				t.Fatalf("valid request: %d %s", recorder.Code, recorder.Body.String())
			}
			entries, err := os.ReadDir(tempDir)
			if err != nil || len(entries) != 0 {
				t.Fatalf("multipart temporary files were not cleaned up: %v, %v", entries, err)
			}
		})
	}
}

func TestRegisterJSONWithoutAvatarStillWorks(t *testing.T) {
	svc := &avatarServiceStub{}
	handler := NewHandler(svc, nil, testAvatarTypes)
	request := httptest.NewRequest(http.MethodPost, "/users/register", bytes.NewBufferString(`{"nickname":"user","email":"user@example.com","password":"Password1","passwordConfirm":"Password1"}`))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	handler.Register(recorder, request)
	if recorder.Code != http.StatusCreated || svc.calls != 1 || svc.contentType != "" {
		t.Fatalf("JSON registration: status=%d, service=%+v", recorder.Code, svc)
	}
}

func TestWebPDimensionsRejectMalformedEnvelopeAndOversizeCanvas(t *testing.T) {
	fixtures := avatarFixtures(t)
	valid := fixtures["image/webp"]
	for _, data := range [][]byte{valid, fixtures["webp-lossy"], fixtures["webp-extended"]} {
		width, height, err := webpDimensions(data)
		if err != nil || width != 2 || height != 3 {
			t.Fatalf("valid WebP: %dx%d, %v", width, height, err)
		}
	}
	for _, data := range [][]byte{valid[:20], append(bytes.Clone(valid), 0), bytes.Replace(valid, []byte("VP8L"), []byte("HTML"), 1)} {
		if _, _, err := webpDimensions(data); !errors.Is(err, errInvalidAvatar) {
			t.Fatalf("malformed WebP accepted: %v", err)
		}
	}

	oversize := bytes.Clone(valid)
	// Lossless WebP packs width-1 into the low 14 bits after its 0x2f signature.
	bits := binary.LittleEndian.Uint32(oversize[21:25])
	binary.LittleEndian.PutUint32(oversize[21:25], bits&^0x3fff|uint32(maxAvatarDimension))
	handler := NewHandler(nil, nil, testAvatarTypes)
	if _, err := handler.validateAvatar(bytes.NewReader(oversize)); !errors.Is(err, errAvatarDimensions) {
		t.Fatalf("oversize WebP canvas accepted: %v", err)
	}
}

func avatarFixtures(t *testing.T) map[string][]byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 3))
	img.Set(0, 0, color.RGBA{R: 12, G: 34, B: 56, A: 255})
	var pngData, jpegData, gifData bytes.Buffer
	for _, err := range []error{png.Encode(&pngData, img), jpeg.Encode(&jpegData, img, nil), gif.Encode(&gifData, img, nil)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	fixtures := map[string][]byte{"image/png": pngData.Bytes(), "image/jpeg": jpegData.Bytes(), "image/gif": gifData.Bytes()}
	for name, encoded := range map[string]string{
		"image/webp":    "UklGRh4AAABXRUJQVlA4TBEAAAAvAYAAAAdQkTIUp/+BiOh/AAA=",
		"webp-lossy":    "UklGRjAAAABXRUJQVlA4ICQAAABQAQCdASoCAAMAAUAmJQBOgC6gAP77LkvF3YjjJ4dVU9ffoAA=",
		"webp-extended": "UklGRlIAAABXRUJQVlA4WAoAAAAQAAAAAQAAAgAAQUxQSAcAAAAAgICAgICAAFZQOCAkAAAAUAEAnQEqAgADAAFAJiUAToAuoAD++y5Lxd2I4yeHVVPX36AA",
	} {
		data, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			t.Fatal(err)
		}
		fixtures[name] = data
	}
	return fixtures
}

func avatarMultipartRequest(t *testing.T, filename, contentType string, data []byte) *http.Request {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for key, value := range map[string]string{"nickname": "user", "email": "user@example.com", "password": "Password1", "passwordConfirm": "Password1"} {
		if err := writer.WriteField(key, value); err != nil {
			t.Fatal(err)
		}
	}
	headers := make(textproto.MIMEHeader)
	headers.Set("Content-Disposition", `form-data; name="avatar"; filename="`+filename+`"`)
	headers.Set("Content-Type", contentType)
	part, err := writer.CreatePart(headers)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/users/avatar", &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	return request
}

func serveAvatarEndpoint(t *testing.T, handler *Handler, endpoint string, recorder *httptest.ResponseRecorder, request *http.Request) {
	t.Helper()
	if endpoint == "register" {
		handler.Register(recorder, request)
		return
	}
	provider := jwtprovider.New("avatar-test-secret", time.Hour)
	token, err := provider.CreateUserToken(context.Background(), "session", "user", "User")
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	middleware.NewAuth(provider).AuthMiddleware(http.HandlerFunc(handler.UploadAvatar)).ServeHTTP(recorder, request)
}

type avatarServiceStub struct {
	IService
	calls       int
	contentType string
	filename    string
	size        int64
	data        []byte
}

func (s *avatarServiceStub) Register(_ context.Context, req dto.RegisterRequest) (*dto.RegisterResponse, error) {
	s.calls++
	s.contentType, s.filename, s.size = req.AvatarType, req.AvatarFilename, req.AvatarSize
	if req.Avatar != nil {
		var err error
		s.data, err = io.ReadAll(req.Avatar)
		if err != nil {
			return nil, err
		}
	}
	return &dto.RegisterResponse{}, nil
}

func (s *avatarServiceStub) UploadAvatar(_ context.Context, req dto.UploadAvatarRequest) (*dto.UploadAvatarResponse, error) {
	s.calls++
	s.contentType, s.filename, s.size = req.ContentType, req.Filename, req.Size
	var err error
	s.data, err = io.ReadAll(req.File)
	if err != nil {
		return nil, err
	}
	return &dto.UploadAvatarResponse{URL: "/avatars/avatar.png"}, nil
}
