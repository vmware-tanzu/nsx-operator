/* Copyright © 2021 VMware, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package util

import (
	"bytes"
	"crypto/sha1" // #nosec G505: not used for security purposes
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"

	apierrors "github.com/vmware/vsphere-automation-sdk-go/lib/vapi/std/errors"
	"github.com/vmware/vsphere-automation-sdk-go/runtime/bindings"
	"github.com/vmware/vsphere-automation-sdk-go/runtime/data"
	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/logger"
)

var log = logger.Log

const (
	HeaderAuthorization = "Authorization"
)

var (
	HttpCommonError   = errors.New("received HTTP Error")             //nolint:staticcheck // ST1012: public vars exported before naming convention was enforced
	HttpNotFoundError = errors.New("received HTTP Not Found Error")   //nolint:staticcheck // ST1012: public vars exported before naming convention was enforced
	HttpBadRequest    = errors.New("received HTTP Bad Request Error") //nolint:staticcheck // ST1012: public vars exported before naming convention was enforced
)

// ErrorDetail is error detail which info extracted from http.Response.Body.
type ErrorDetail struct {
	StatusCode         int
	ErrorCode          int
	RelatedErrorCodes  []int
	RelatedStatusCodes []string
	Details            string
}

// PortAddress is used when named port is specified.
type PortAddress struct {
	// Port is the port number.
	Port int `json:"port"`
	// IPs is a list of IPs associated to port number.
	IPs []string `json:"ips"`
}

func (e *ErrorDetail) Error() string {
	msg := fmt.Sprintf("StatusCode is %d,", e.StatusCode)
	if e.ErrorCode > 0 {
		msg += fmt.Sprintf("ErrorCode is %d,", e.ErrorCode)
	}
	if len(e.RelatedErrorCodes) > 0 {
		msg += fmt.Sprintf("RelatedErrorCodes is %v,", e.RelatedErrorCodes)
	}
	if len(e.RelatedStatusCodes) > 0 {
		msg += fmt.Sprintf("RelatedStatusCodes is %v,", e.RelatedStatusCodes)
	}
	if len(e.Details) > 0 {
		msg += fmt.Sprintf("Detail is %s", e.Details)
	}
	return msg
}

type responseBody struct {
	ErrorCode  int             `json:"error_code"`
	RelatedErr []relatedErrors `json:"related_errors"`
	ErrorMsg   string          `json:"error_message"`
}

type relatedErrors struct {
	HTTPStatus   string `json:"httpStatus"`
	ErrorCode    int    `json:"error_code"`
	ErrorMessage string `json:"error_message"`
}

var (
	groundTriggers     = []string{"ConnectionError", "Timeout"}
	retriables         = []string{"APITransactionAborted", "CannotConnectToServer", "ServerBusy"}
	regenerateTriggers = []string{"InvalidCredentials", "ClientCertificateNotTrusted", "BadXSRFToken"}
	categoryTable      = map[string][]string{"groundTriggers": groundTriggers, "retriables": retriables, "regenerateTriggers": regenerateTriggers}
)

func category(err error, cate string) bool {
	if err == nil {
		return false
	}
	table := categoryTable[cate]
	for _, e := range table {
		fn := strings.Split(reflect.TypeOf(err).String(), ".")
		var name string
		if len(fn) == 1 {
			name = fn[0]
		} else {
			name = fn[1]
		}
		if e == name {
			return true
		}
	}
	return false
}

// ShouldGroundPoint checks if it's a error which grounds an endpoint.
func ShouldGroundPoint(err error) bool {
	return category(err, "groundTriggers")
}

// ShouldRetry checks if it's a retriable error.
func ShouldRetry(err error) bool {
	return category(err, "retriables")
}

// ShouldRegenerate check if it's a error should regenerate pool.
func ShouldRegenerate(err error) bool {
	return category(err, "regenerateTriggers")
}

// InitErrorFromResponse returns error based on http.Response
func InitErrorFromResponse(host string, statusCode int, body []byte) NsxError {
	detail, err := extractHTTPDetailFromBody(host, statusCode, body)
	if err != nil {
		return CreateGeneralManagerError(host, "decode body", err.Error())
	}
	if detail.ErrorCode == 0 || detail.StatusCode == http.StatusOK {
		return nil
	}
	return httpErrortoNSXError(&detail)
}

func dumpResponseBody(body []byte, statusCode int) {
	var parsedBody interface{}
	if err := json.Unmarshal(body, &parsedBody); err == nil {
		log.Debug("HTTP resp", "status code", statusCode, "body", parsedBody)
	} else {
		log.Debug("HTTP resp", "status code", statusCode, "body", string(body))
	}
}

func extractHTTPDetailFromBody(host string, statusCode int, body []byte) (ErrorDetail, error) {
	ec := ErrorDetail{StatusCode: statusCode}
	if len(body) == 0 {
		return ec, nil
	}
	var res responseBody
	if err := json.Unmarshal(body, &res); err != nil {
		log.Error(err, "Failed to decode response body for extracting HTTP detail")
		return ec, CreateGeneralManagerError(host, "decode body", err.Error())
	}
	dumpResponseBody(body, statusCode)
	ec.ErrorCode = res.ErrorCode
	msg := []string{res.ErrorMsg}
	for _, a := range res.RelatedErr {
		ec.RelatedErrorCodes = append(ec.RelatedErrorCodes, a.ErrorCode)
		ec.RelatedStatusCodes = append(ec.RelatedStatusCodes, a.HTTPStatus)
		msg = append(msg, a.ErrorMessage)
	}
	ec.Details = res.ErrorMsg
	ec.Details += strings.Join(msg, " ")
	return ec, nil
}

type errFactory func() NsxError
type errmap map[string]errFactory

var (
	errorTable = map[string]errmap{
		"404": // http.StatusNotFound
		{
			"202":     func() NsxError { return &BackendResourceNotFound{} },
			"500090":  func() NsxError { return &StaleRevision{} },
			"default": func() NsxError { return &ResourceNotFound{} },
		},
		"400": // http.StatusBadRequest
		{
			"60508":  func() NsxError { return &NsxIndexingInProgress{} },
			"60514":  func() NsxError { return &NsxSearchTimeout{} },
			"60515":  func() NsxError { return &NsxSearchOutOfSync{} },
			"8327":   func() NsxError { return &NsxOverlapVlan{} },
			"640873": func() NsxError { return &NsxOverlapVlan{} },
			"500045": func() NsxError { return &NsxPendingDelete{} },
			"500030": func() NsxError { return &ResourceInUse{} },
			"500087": func() NsxError { return &StaleRevision{} },
			"500105": func() NsxError { return &NsxOverlapAddresses{} },
			"500232": func() NsxError { return &StaleRevision{} },
			"503040": func() NsxError { return &NsxSegmentWithVM{} },
			"100148": func() NsxError { return &StaleRevision{} },
		},
		"500": // http.StatusInternalServerError
		{
			"98":  func() NsxError { return &CannotConnectToServer{} },
			"99":  func() NsxError { return &ClientCertificateNotTrusted{} },
			"607": func() NsxError { return &APITransactionAborted{} },
		},
		"403": // http.StatusForbidden
		{
			"98":  func() NsxError { return &BadXSRFToken{} },
			"403": func() NsxError { return &InvalidCredentials{} },
			"505": func() NsxError { return &InvalidLicense{} },
		},
		"401": // http.StatusUnauthorized
		{
			"98":  &BadXSRFToken{},
			"403": &InvalidCredentials{},
			"505": &InvalidLicense{},
		},
	}

	errorTable1 = map[string]errFactory{
		"409":// http.StatusConflict
		func() NsxError { return &StaleRevision{} },
		"412":// http.StatusPreconditionFailed
		func() NsxError { return &StaleRevision{} },
		"429":// http.statusTooManyRequests
		func() NsxError { return &TooManyRequests{} },
		"503":// http.StatusServiceUnavailable
		func() NsxError { return &ServiceUnavailable{} },
	}
)

func httpErrortoNSXError(detail *ErrorDetail) NsxError {
	statusCode := detail.StatusCode
	errorCode := detail.ErrorCode
	relatedErrorCode := detail.RelatedErrorCodes

	if e, ok := errorTable[strconv.Itoa(statusCode)]; ok {
		if errorCode > 0 {
			if factory, ok := e[strconv.Itoa(errorCode)]; ok {
				err := factory()
				err.setDetail(detail)
				return err
			}
		}
		if len(relatedErrorCode) > 0 {
			for _, i := range relatedErrorCode {
				if factory, ok := e[strconv.Itoa(i)]; ok {
					err := factory()
					err.setDetail(detail)
					return err
				}
			}
		}
		if factory, ok := e["default"]; ok {
			err := factory()
			err.setDetail(detail)
			return err
		}
	}
	if factory, ok := errorTable1[strconv.Itoa(statusCode)]; ok {
		err := factory()
		err.setDetail(detail)
		return err
	}
	return CreateGeneralManagerError("", "", detail.Error())
}

func HandleHTTPResponse(response *http.Response, result interface{}, debug bool) (error, []byte) { //nolint:staticcheck // ST1008: exported before convention; changing signature would break callers
	body, err := io.ReadAll(response.Body)
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusAccepted && response.StatusCode != http.StatusCreated {
		err := HttpCommonError
		if response.StatusCode == http.StatusNotFound {
			err = HttpNotFoundError
		}
		if response.StatusCode == http.StatusBadRequest {
			err = HttpBadRequest
		}
		log.Error(err, "HTTP resp", "status", response.StatusCode, "request URL", response.Request.URL, "response body", string(body))
		return err, nil
	}
	if err != nil || body == nil {
		return err, body
	}
	if result == nil {
		return nil, nil
	}

	if err := json.Unmarshal(body, result); err != nil {
		log.Error(err, "Failed to convert HTTP response to result", "result type", result)
		return err, body
	}
	if debug {
		dumpResponseBody(body, response.StatusCode)
	}
	return nil, body
}

func MergeAddressByPort(portAddressOriginal []PortAddress) []PortAddress {
	var portAddress []PortAddress
	var sortKeys []int
	mappedPorts := make(map[int][]string)
	for _, pa := range portAddressOriginal {
		if _, ok := mappedPorts[pa.Port]; !ok {
			sortKeys = append(sortKeys, pa.Port)
			mappedPorts[pa.Port] = pa.IPs
		} else {
			mappedPorts[pa.Port] = append(mappedPorts[pa.Port], pa.IPs...)
		}
	}
	sort.Ints(sortKeys)
	for _, key := range sortKeys {
		portAddress = append(portAddress, PortAddress{Port: key, IPs: mappedPorts[key]})
	}
	return portAddress
}

func sanitizeHeaders(headers http.Header) http.Header {
	safeHeaders := make(http.Header)
	for key, values := range headers {
		if key == HeaderAuthorization {
			safeHeaders[key] = []string{"--- CENSORED ---"}
		} else {
			safeHeaders[key] = values
		}
	}
	return safeHeaders
}

func DumpHttpRequest(request *http.Request) {
	var body []byte
	var err error
	if request == nil {
		return
	}
	if request.Body == nil {
		return
	}
	// Read body
	body, err = io.ReadAll(request.Body)
	if err != nil {
		return
	}
	// Restore body for subsequent consumers
	request.Body.Close()
	request.Body = io.NopCloser(bytes.NewReader(body))

	// Try to log JSON bodies as structured objects to avoid escaped quotes/backslashes in logs
	bodyField := any(string(body))
	contentType := ""
	if request.Header != nil {
		contentType = request.Header.Get("Content-Type")
	}
	if strings.Contains(strings.ToLower(contentType), "application/json") {
		var parsed any
		if len(body) > 0 && json.Unmarshal(body, &parsed) == nil {
			bodyField = parsed
		}
	}

	log.Trace("HTTP req", "url", request.URL, "method", request.Method, "body", bodyField, "head", sanitizeHeaders(request.Header))
}

type NSXApiError struct {
	*model.ApiError
	apierrors.ErrorTypeEnum
}

func NewNSXApiError(apiError *model.ApiError, errorType apierrors.ErrorTypeEnum) *NSXApiError {
	return &NSXApiError{
		ApiError:      apiError,
		ErrorTypeEnum: errorType,
	}
}

func (e *NSXApiError) Error() string {
	if e.ApiError != nil {
		apierror := e.ApiError
		msg := fmt.Sprintf("nsx error code: %d, message: %s",
			safeInt(apierror.ErrorCode), safeString(apierror.ErrorMessage))

		details := safeString(apierror.Details)
		if details != "" {
			msg += fmt.Sprintf(", details: %s", details)
		}

		relatedErrStr := relatedErrorsToString(apierror.RelatedErrors)
		if relatedErrStr != "nil" && relatedErrStr != "[]" {
			msg += fmt.Sprintf(", related error: %s", relatedErrStr)
		}

		return msg
	}
	return "SDKError: unknown error"
}

func (e *NSXApiError) Type() apierrors.ErrorTypeEnum {
	return e.ErrorTypeEnum
}

// TransNSXApiError processes an error and returns a formatted NSX API error message if applicable.
// If the processed API error is nil, return the original error
func TransNSXApiError(err error) error {
	if err == nil {
		return err
	}
	apierror, errorType := DumpAPIError(err)
	if apierror == nil {
		return err
	}
	return NewNSXApiError(apierror, *errorType)
}

// ConvertToRetryAfterError checks if err or any error in its chain is or can be converted to a RetryAfterError.
func ConvertToRetryAfterError(err error) (RetryAfterError, bool) {
	if err == nil {
		return nil, false
	}
	if retryAfterErr, ok := AsRetryAfterError(err); ok {
		return retryAfterErr, true
	}
	var nsxApiErr *NSXApiError
	if errors.As(err, &nsxApiErr) && nsxApiErr.ApiError != nil {
		if retryAfterErr, ok := apiErrorToRetryAfterError(nsxApiErr.ApiError); ok {
			return retryAfterErr, true
		}
	}
	if apiError, _ := DumpAPIError(err); apiError != nil {
		if retryAfterErr, ok := apiErrorToRetryAfterError(apiError); ok {
			return retryAfterErr, true
		}
	}
	return nil, false
}

func apiErrorToRetryAfterError(err *model.ApiError) (RetryAfterError, bool) {
	if err == nil {
		return nil, false
	}
	if isPendingDeleteCode(err.ErrorCode) {
		return toNsxPendingDelete(err.ErrorCode, err.ErrorMessage, err.Details), true
	}
	for _, rel := range err.RelatedErrors {
		if isPendingDeleteCode(rel.ErrorCode) {
			return toNsxPendingDelete(rel.ErrorCode, rel.ErrorMessage, rel.Details), true
		}
	}
	return nil, false
}

func isPendingDeleteCode(code *int64) bool {
	return code != nil && *code == int64(PendingDeleteErrorCode)
}

func toNsxPendingDelete(code *int64, errMsg, details *string) *NsxPendingDelete {
	nsxErr := CreateNsxPendingDelete()
	if errMsg != nil {
		nsxErr.msg = *errMsg
	}
	if code != nil {
		nsxErr.setDetail(&ErrorDetail{
			ErrorCode: int(*code),
			Details:   safeString(details),
		})
	}
	return nsxErr
}

func relatedErrorToString(err *model.RelatedApiError) string {
	if err == nil {
		return "nil"
	}

	details := safeString(err.Details)
	if details != "" {
		return fmt.Sprintf(
			"{Details: %s, ErrorCode: %d, ErrorMessage: %s, ModuleName: %s}",
			details,
			safeInt(err.ErrorCode),
			safeString(err.ErrorMessage),
			safeString(err.ModuleName),
		)
	}
	return fmt.Sprintf(
		"{ErrorCode: %d, ErrorMessage: %s, ModuleName: %s}",
		safeInt(err.ErrorCode),
		safeString(err.ErrorMessage),
		safeString(err.ModuleName),
	)
}

func relatedErrorsToString(errors []model.RelatedApiError) string {
	if errors == nil {
		return "nil"
	}

	var errorStrings []string
	for i := 0; i < len(errors); i++ {
		currentErr := errors[i]
		errorStrings = append(errorStrings, relatedErrorToString(&currentErr))
	}

	return fmt.Sprintf("[%s]", strings.Join(errorStrings, ", "))
}

func safeString(ptr *string) string {
	if ptr == nil {
		return ""
	}
	return *ptr
}

func safeInt(ptr *int64) int64 {
	if ptr == nil {
		return 0
	}
	return *ptr
}

// if ApiError is nil, check ErrorTypeEnum, such as ServiceUnavailable
// if both return value are nil, the error is not on the list
// there is no httpstatus, ApiError does't include it
func DumpAPIError(err error) (*model.ApiError, *apierrors.ErrorTypeEnum) {
	switch i := err.(type) {
	case apierrors.AlreadyExists:
		return castApiError(i.Data), i.ErrorType
	case apierrors.AlreadyInDesiredState:
		return castApiError(i.Data), i.ErrorType
	case apierrors.Canceled:
		return castApiError(i.Data), i.ErrorType
	case apierrors.ConcurrentChange:
		return castApiError(i.Data), i.ErrorType
	case apierrors.Error:
		return castApiError(i.Data), i.ErrorType
	case apierrors.FeatureInUse:
		return castApiError(i.Data), i.ErrorType
	case apierrors.InternalServerError:
		return castApiError(i.Data), i.ErrorType
	case apierrors.InvalidRequest:
		return castApiError(i.Data), i.ErrorType
	case apierrors.InvalidArgument:
		return castApiError(i.Data), i.ErrorType
	case apierrors.InvalidElementConfiguration:
		return castApiError(i.Data), i.ErrorType
	case apierrors.InvalidElementType:
		return castApiError(i.Data), i.ErrorType
	case apierrors.NotAllowedInCurrentState:
		return castApiError(i.Data), i.ErrorType
	case apierrors.NotFound:
		return castApiError(i.Data), i.ErrorType
	case apierrors.OperationNotFound:
		return castApiError(i.Data), i.ErrorType
	case apierrors.ResourceBusy:
		return castApiError(i.Data), i.ErrorType
	case apierrors.ResourceInUse:
		return castApiError(i.Data), i.ErrorType
	case apierrors.ResourceInaccessible:
		return castApiError(i.Data), i.ErrorType
	case apierrors.ServiceUnavailable:
		return castApiError(i.Data), i.ErrorType
	case apierrors.TimedOut:
		return castApiError(i.Data), i.ErrorType
	case apierrors.UnableToAllocateResource:
		return castApiError(i.Data), i.ErrorType
	case apierrors.Unauthenticated:
		return castApiError(i.Data), i.ErrorType
	case apierrors.Unauthorized:
		return castApiError(i.Data), i.ErrorType
	case apierrors.UnexpectedInput:
		return castApiError(i.Data), i.ErrorType
	case apierrors.Unsupported:
		return castApiError(i.Data), i.ErrorType
	case apierrors.UnverifiedPeer:
		return castApiError(i.Data), i.ErrorType
	default:
		log.Info("Dump api error", "error not supported", err)
		return nil, nil
	}
}

func castApiError(apiErrorDataValue *data.StructValue) *model.ApiError {
	info := "Dump api error"
	if apiErrorDataValue == nil {
		log.Info(info, "no extra error info", apiErrorDataValue)
		return nil
	}
	typeConverter := bindings.NewTypeConverter()
	data, err := typeConverter.ConvertToGolang(apiErrorDataValue, model.ApiErrorBindingType())
	if err != nil && isEmptyAPIError(data.(model.ApiError)) {
		log.Error(err[0], info)
		return nil
	}
	apiError, ok := data.(model.ApiError)
	if !ok {
		log.Info(info, "error raw data", data)
		return nil
	}
	return &apiError
}

func isEmptyAPIError(apiError model.ApiError) bool {
	return apiError.ErrorCode == nil && apiError.ErrorMessage == nil
}

func VerifyNsxCertWithThumbprint(der []byte, thumbprint string) error {
	tbRaw := strings.ToLower(strings.TrimSpace(strings.ReplaceAll(thumbprint, ":", "")))
	var tbFromCert string
	if len(tbRaw) == 40 {
		// SHA-1
		digest := sha1.Sum(der) // #nosec G401: not used
		tbFromCert = hex.EncodeToString(digest[:])
	} else if len(tbRaw) == 64 {
		// SHA-256
		digest := sha256.Sum256(der)
		tbFromCert = hex.EncodeToString(digest[:])
	} else {
		err := errors.New("invalid thumbprint format")
		log.Error(err, "Unknown thumbprint length", "thumbprint", tbRaw)
		return err
	}

	if strings.Compare(tbRaw, tbFromCert) == 0 {
		return nil
	}

	err := errors.New("server certificate didn't match trusted fingerprint")
	log.Error(err, "Verify thumbprint", "server", tbFromCert, "local", tbRaw)
	return err
}

// GetTLSConfigForCert builds a TLS config from the first PEM certificate in pemCerts.
// When isLeafCert is true, the server's leaf certificate must exactly match the
// configured certificate, even if that certificate has IsCA set. When false, a CA
// certificate is trusted for standard TLS verification; a non-CA certificate is
// pinned using the same exact match. Pinning compares DER bytes and replaces
// standard certificate chain and hostname verification.
// It returns an error if the PEM block is invalid or cannot be parsed as a certificate.
func GetTLSConfigForCert(pemCerts []byte, isLeafCert bool) (*tls.Config, error) {
	block, _ := pem.Decode(pemCerts)
	if block == nil {
		err := errors.New("decode ca file fail")
		log.Error(err, "Failed to decode cert", "pem", pemCerts)
		return nil, err
	}
	if block.Type != "CERTIFICATE" || len(block.Headers) != 0 {
		err := errors.New("pem not certificate or header not found")
		log.Error(err, "Failed to decode cert", "pem", pemCerts)
		return nil, err
	}

	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		log.Error(err, "Failed to decode cert", "pem", pemCerts)
		return nil, err
	}

	log.Info("Dump CERT", "IsCA", cert.IsCA, "Subject", cert.Subject.String(), "IPAddresses", cert.IPAddresses, "DNSNames", cert.DNSNames)

	// Native cert verification in case of CA cert
	if cert.IsCA && !isLeafCert {
		log.Info("Configured CA cert", "subject", cert.Subject)
		certPool := x509.NewCertPool()
		certPool.AddCert(cert)
		// #nosec G402: ignore insecure options
		config := &tls.Config{
			RootCAs: certPool,
		}
		return config, nil
	}

	// Exact DER matching for leaf certificates (certificate pinning)
	// #nosec G402: ignore insecure options
	config := &tls.Config{
		InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if cs.PeerCertificates == nil || cs.PeerCertificates[0] == nil {
				err := errors.New("server didn't present cert")
				log.Error(err, "Verify cert")
				return err
			}
			if !bytes.Equal(cs.PeerCertificates[0].Raw, cert.Raw) {
				err := errors.New("server certificate didn't match pinned leaf cert")
				log.Error(err, "Verify cert")
				return err
			}
			return nil
		},
	}
	log.Info("Configured cert pining", "subject", cert.Subject)
	return config, nil
}

func FindTag(tags []model.Tag, tagScope string) string {
	for _, tag := range tags {
		if tag.Scope != nil && *tag.Scope == tagScope && tag.Tag != nil {
			return *tag.Tag
		}
	}
	return ""
}

func CasttoPointer(obj interface{}) interface{} {
	if obj == nil {
		return nil
	}
	if reflect.TypeOf(obj).Kind() == reflect.Ptr {
		return obj
	}

	pointer := reflect.New(reflect.TypeOf(obj))
	pointer.Elem().Set(reflect.ValueOf(obj))
	return pointer.Interface()
}

func UpdateURL(reqUrl *url.URL, nsxtHost string) {
	urls := strings.Split(reqUrl.Path, "/")
	index := 0
	// check if it's request sent to envoy
	if strings.Contains(reqUrl.Host, "localhost") {
		for i, url := range urls {
			if url == "http1" {
				index = i
				break
			}
		}
	}
	if index == 0 {
		reqUrl.Host = nsxtHost
	} else {
		urls[index+1] = nsxtHost
		reqUrl.Path = strings.Join(urls, "/")
	}
}

const (
	X509_PEM_HEADER = "-----BEGIN CERTIFICATE-----"
	X509_PEM_FOOTER = "-----END CERTIFICATE-----"
)

func CertPemBytesToHeader(caFile string) string {
	certPem, err := os.ReadFile(caFile)
	cert := ""
	if err != nil {
		cert = caFile
	} else {
		cert = string(certPem)
	}
	certIdx := strings.Index(cert, X509_PEM_FOOTER)
	if certIdx > 0 {
		cert = cert[:certIdx]
	} else {
		log.Info("Not found pem footer", "cert", cert)
		return ""
	}
	cert = strings.ReplaceAll(cert, X509_PEM_HEADER, "")
	cert = strings.ReplaceAll(cert, X509_PEM_FOOTER, "")
	cert = strings.ReplaceAll(cert, "\n", "")
	return strings.TrimSpace(cert)
}

func UpdateRequestURL(reqUrl *url.URL, nsxtHost string, thumbprint string) {
	urls := strings.Split(reqUrl.Path, "/")
	index := 0
	// check if it's request sent to envoy
	if strings.Contains(reqUrl.Host, "localhost") {
		for i, url := range urls {
			if url == "http1" {
				index = i
				break
			}
		}
	}
	if index == 0 {
		reqUrl.Host = nsxtHost
	} else {
		urls[index+1] = nsxtHost
		if strings.Contains(urls[1], "external-tp") {
			urls[index+3] = thumbprint
		}
		reqUrl.Path = strings.Join(urls, "/")
	}
}

func MergeArraysWithoutDuplicate[T comparable](oldArray []T, newArray []T) []T {
	if len(oldArray) == 0 {
		return newArray
	}
	if len(newArray) == 0 {
		return oldArray
	}
	set := sets.New(oldArray...)
	set.Insert(newArray...)
	return set.UnsortedList()
}

func CompareArraysWithoutOrder[T comparable](oldArray []T, newArray []T) bool {
	if len(oldArray) != len(newArray) {
		return false
	}
	oldSet := sets.New(oldArray...)
	newSet := sets.New(newArray...)
	return oldSet.Equal(newSet)
}

func DiffArrays[T comparable](firstArray []T, secondArray []T) []T {
	firstSet := sets.New(firstArray...)
	secondSet := sets.New(secondArray...)
	diffSet := firstSet.Difference(secondSet)
	return diffSet.UnsortedList()
}

// IsCCPConnectionCapacityFullError reports NSX API error 610139 (cluster control plane connection capacity full).
// It follows errors.Unwrap so wrapped errors are recognized.
func IsCCPConnectionCapacityFullError(err error) bool {
	for err != nil {
		if apiErr, ok := err.(*NSXApiError); ok && apiErr.ApiError != nil {
			if apiErr.ErrorCode != nil && *apiErr.ErrorCode == CCPConnectionCapacityFullErrorCode {
				return true
			}
			for i := range apiErr.RelatedErrors {
				rel := &apiErr.RelatedErrors[i]
				if rel.ErrorCode != nil && *rel.ErrorCode == CCPConnectionCapacityFullErrorCode {
					return true
				}
			}
		}
		err = errors.Unwrap(err)
	}
	return false
}

func IsInvalidLicense(err error) bool {
	invalidLicense := false
	if apiErr, ok := err.(*NSXApiError); ok {
		errorMessage := ""
		for _, apiErrItem := range apiErr.RelatedErrors {
			if *apiErrItem.ErrorCode == InvalidLicenseErrorCode {
				invalidLicense = true
				errorMessage = *apiErrItem.ErrorMessage
			}
		}
		if *apiErr.ErrorCode == InvalidLicenseErrorCode {
			invalidLicense = true
			errorMessage = *apiErr.ErrorMessage
		}
		if invalidLicense {
			UpdateDFWLicense(false)
			log.Error(err, "Invalid license, nsx-operator will restart", "error message", errorMessage)
		}
	}
	return invalidLicense
}

func ParseDHCPMode(mode string) string {
	switch mode {
	case v1alpha1.DHCPConfigModeDeactivated:
		return "DHCP_DEACTIVATED"
	case v1alpha1.DHCPConfigModeServer:
		return "DHCP_SERVER"
	case v1alpha1.DHCPConfigModeRelay:
		return "DHCP_RELAY"
	case string(v1alpha1.DHCPv6ConfigModeServerStateless):
		return "DHCP_SERVER_STATELESS"
	default:
		log.Error(nil, "Failed to parse DHCP mode", "mode", mode)
		return ""
	}
}

func IsVpcOverlapVlanError(err error) bool {
	if err == nil {
		return false
	}
	if nsxApiErr, ok := err.(*NSXApiError); ok {
		if nsxApiErr.ErrorCode != nil && *nsxApiErr.ErrorCode == VpcOverlapVlanErrorCode {
			return true
		}
		for _, relatedErr := range nsxApiErr.RelatedErrors {
			if relatedErr.ErrorCode != nil && *relatedErr.ErrorCode == VpcOverlapVlanErrorCode {
				return true
			}
		}
	}
	return false
}
