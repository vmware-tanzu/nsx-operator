/* Copyright © 2026 Broadcom, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package dns

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"

	"golang.org/x/net/idna"

	"github.com/vmware/vsphere-automation-sdk-go/services/nsxt/model"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/util/retry"

	"github.com/vmware-tanzu/nsx-operator/pkg/logger"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/common"
	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
	extdns "github.com/vmware-tanzu/nsx-operator/pkg/third_party/externaldns/endpoint"
	"github.com/vmware-tanzu/nsx-operator/pkg/util"
)

var (
	log                               = logger.Log
	_               DNSRecordProvider = (*DNSRecordService)(nil)
	k8sRouteKindSet                   = sets.New(ResourceKindHTTPRoute, ResourceKindGRPCRoute, ResourceKindTLSRoute)
)

// NSX Policy path: /orgs/{org}/projects/{project}/dns-records/{record-id}
var dnsRecordPathRe = regexp.MustCompile(`^/orgs/([^/]+)/projects/([^/]+)/dns-records/([^/]+)$`)

// recordAccessArbitrator ensures that concurrent goroutines cannot perform operations
// on the same logical record within a zone simultaneously. It avoids the memory leaks associated with
// storing a sync.Mutex per record indefinitely.
type recordAccessArbitrator struct {
	mutex       sync.Mutex
	cond        *sync.Cond
	busyRecords map[string]bool
}

var recordArbitrator = func() *recordAccessArbitrator {
	a := &recordAccessArbitrator{
		busyRecords: make(map[string]bool),
	}
	a.cond = sync.NewCond(&a.mutex)
	return a
}()

func dnsZoneLockKey(path string) string {
	return "zone/" + path
}

func getLockKey(zonePath, recordName, recType string) string {
	return "record/" + dnsRecordZonePathRecordNameIndexKey(zonePath, recordName, recType)
}

func addRecordLockKeys(keys map[string]struct{}, rec *model.DnsRecord) {
	if rec.RecordName != nil && rec.ZonePath != nil && rec.RecordType != nil {
		keys[getLockKey(*rec.ZonePath, *rec.RecordName, *rec.RecordType)] = struct{}{}
	} else if rec.Path != nil && *rec.Path != "" {
		// Incomplete restored records can only be locked by their physical path.
		keys["record-path/"+*rec.Path] = struct{}{}
	}
}

func (a *recordAccessArbitrator) lock(lockKey string) {
	a.cond.L.Lock()
	defer a.cond.L.Unlock()
	for a.busyRecords[lockKey] {
		a.cond.Wait()
	}
	a.busyRecords[lockKey] = true
}

func (a *recordAccessArbitrator) unlock(lockKey string) {
	a.cond.L.Lock()
	defer a.cond.L.Unlock()
	delete(a.busyRecords, lockKey)
	a.cond.Broadcast()
}

// dnsZoneCache is a thread-safe zone path → DNS domain name cache.
type dnsZoneCache struct {
	mu sync.RWMutex
	m  map[string]string
}

func newDNSZoneCache() *dnsZoneCache {
	return &dnsZoneCache{m: make(map[string]string)}
}

// NewDNSZoneCacheFromMap creates a dnsZoneCache pre-populated from m.
func NewDNSZoneCacheFromMap(m map[string]string) *dnsZoneCache {
	c := newDNSZoneCache()
	for k, v := range m {
		c.m[k] = v
	}
	return c
}

func (c *dnsZoneCache) get(key string) (string, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	v, ok := c.m[key]
	return v, ok
}

func (c *dnsZoneCache) set(key, value string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.m[key] = value
}

func (c *dnsZoneCache) delete(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.m, key)
}

// DNSRecordService reconciles DNS records against NSX and maintains the local stores.
type DNSRecordService struct {
	common.Service
	VPCService       common.VPCServiceProvider
	DNSRecordStore   *RecordStore
	DNSZoneMap       *dnsZoneCache
	DnsRecordBuilder *common.PolicyTreeBuilder[*model.DnsRecord]

	disabled          bool // startup feature gate; keep an empty service for existing callers
	zoneChangeMu      sync.RWMutex
	zoneChangeHandler func(string)
}

// SetDNSZoneChangeHandler registers a non-blocking notification handler.
func (s *DNSRecordService) SetDNSZoneChangeHandler(handler func(string)) {
	s.zoneChangeMu.Lock()
	defer s.zoneChangeMu.Unlock()
	s.zoneChangeHandler = handler
}

func (s *DNSRecordService) notifyDNSZoneChanges(paths []string) {
	s.zoneChangeMu.RLock()
	handler := s.zoneChangeHandler
	s.zoneChangeMu.RUnlock()
	if handler != nil {
		for _, path := range paths {
			handler(path)
		}
	}
}

var fqdnIDNA = idna.New(idna.MapForLookup(), idna.Transitional(true), idna.StrictDomainName(false))

// normalizeFQDN follows DNS case and trailing-dot rules and normalizes IDNA labels.
func normalizeFQDN(name string) string {
	labels := strings.Split(strings.TrimSuffix(strings.TrimSpace(name), "."), ".")
	for i, label := range labels {
		if !strings.Contains(label, "_") {
			if normalized, err := fqdnIDNA.ToUnicode(label); err == nil {
				label = normalized
			}
		}
		labels[i] = strings.ToLower(label)
	}
	return strings.Join(labels, ".")
}

func equalFQDN(a, b string) bool {
	return a == b || normalizeFQDN(a) == normalizeFQDN(b)
}

// getInvolvedRecordLockKeys returns the logical lock keys for all records involved in this batch.
// This includes the records the batch *wants* to manage, as well as the records the owner *currently* owns.
func (s *DNSRecordService) getInvolvedRecordLockKeys(batch *AggregatedDNSEndpoints) (lockKeys []string) {
	involvedLockKeys := make(map[string]struct{})

	if batch.Owner != nil {
		for _, row := range batch.Rows {
			involvedLockKeys[getLockKey(row.zonePath, row.nsxRecordName, getNSXDnsRecordType(row.RecordType))] = struct{}{}
			involvedLockKeys[dnsZoneLockKey(row.zonePath)] = struct{}{}
		}

		_, ownedRecs := s.collectRecordsByOwner(batch.Owner.Kind, batch.Owner.GetNamespace(), batch.Owner.GetName())
		for _, rec := range ownedRecs {
			addRecordLockKeys(involvedLockKeys, rec)
			if rec.ZonePath != nil {
				involvedLockKeys[dnsZoneLockKey(*rec.ZonePath)] = struct{}{}
			}
		}
	}

	for k := range involvedLockKeys {
		lockKeys = append(lockKeys, k)
	}
	slices.Sort(lockKeys)

	return lockKeys
}

// GetRecordFQDN reads the backend-computed name, including when an upsert was a no-op.
func (s *DNSRecordService) GetRecordFQDN(row EndpointRow) (string, error) {
	org, project, _, _, err := parseDnsZonePath(row.zonePath)
	if err != nil {
		return "", err
	}
	key := dnsRecordZonePathRecordNameIndexKey(row.zonePath, row.nsxRecordName, strings.ToLower(strings.TrimSpace(row.RecordType)))
	var path string
	for _, cached := range s.DNSRecordStore.GetByIndex(indexKeyDNSRecordZonePathRecordName, key) {
		if cached.MarkedForDelete != nil && *cached.MarkedForDelete {
			continue
		}
		if cached.Path == nil || path != "" {
			return "", fmt.Errorf("DNS record has missing or ambiguous stored identity")
		}
		path = *cached.Path
	}
	pathOrg, pathProject, id, err := parseDnsRecordPolicyPath(path)
	if err != nil || pathOrg != org || pathProject != project {
		return "", fmt.Errorf("DNS record path %q does not match its zone project", path)
	}
	rec, err := s.NSXClient.DnsRecordsClient.Get(org, project, id)
	if err != nil {
		return "", nsxutil.TransNSXApiError(err)
	}
	if rec.Fqdn == nil || strings.TrimSpace(*rec.Fqdn) == "" {
		return "", fmt.Errorf("NSX DNS record %s returned no FQDN", id)
	}
	return *rec.Fqdn, nil
}

// CreateOrUpdateRecords reconciles owner-scoped DNS rows. Stale-owner cleanup can
// succeed even when desired rows conflict; the returned error still reports that conflict.
func (s *DNSRecordService) CreateOrUpdateRecords(ctx context.Context, batch *AggregatedDNSEndpoints) (bool, error) {
	if s.disabled {
		return false, nil
	}
	var changedZones []string
	// Notify only after releasing record and owner locks.
	defer func() { s.notifyDNSZoneChanges(changedZones) }()
	if batch.Owner != nil {
		ownerKey := "owner/" + batch.Owner.Kind + "/" + batch.Owner.GetNamespace() + "/" + batch.Owner.GetName()
		recordArbitrator.lock(ownerKey)
		defer recordArbitrator.unlock(ownerKey)
	}

	sortedRecordKeys := s.getInvolvedRecordLockKeys(batch)

	// Acquire locks in a deterministic order to prevent deadlocks
	for _, key := range sortedRecordKeys {
		recordArbitrator.lock(key)
	}
	defer func() {
		// unlock in reverse order
		for i := len(sortedRecordKeys) - 1; i >= 0; i-- {
			recordArbitrator.unlock(sortedRecordKeys[i])
		}
	}()

	// Validation happens before acquiring these locks. Reject the entire batch
	// before any NSX writes if a refresh changed a domain in the meantime.
	for _, row := range batch.Rows {
		if row.validatedZoneDomain == "" {
			continue
		}
		if s.DNSZoneMap == nil {
			return false, fmt.Errorf("DNS zone cache is missing; retry endpoint validation")
		}
		domain, found := s.DNSZoneMap.get(row.zonePath)
		if !found || domain != row.validatedZoneDomain {
			return false, fmt.Errorf("DNS zone %s changed after endpoint validation; retry validation", row.zonePath)
		}
	}

	toUpsert, toRemove, planErr := s.applyDNSUpsertRows(batch)

	upsertPaths := sets.New[string]()
	mismatchedZones := sets.New[string]()
	var storeCheckErrors []error
	for _, rec := range toUpsert {
		if rec.Path != nil {
			upsertPaths.Insert(*rec.Path)
		}
	}
	if planErr == nil && !batch.RetainExistingOnly {
		for _, row := range batch.Rows {
			_, path, _ := getRecordIDAndPathAndType(row.nsxRecordName, row.RecordType, row.zonePath)
			// Upserts are checked against the NSX response after the write.
			if upsertPaths.Has(path) {
				continue
			}
			stored := s.DNSRecordStore.GetByKey(path)
			if stored == nil {
				storeCheckErrors = append(storeCheckErrors, fmt.Errorf("NSX record %s missing from store; retry reconciliation", path))
				continue
			}
			if stored.Fqdn == nil || strings.TrimSpace(*stored.Fqdn) == "" {
				storeCheckErrors = append(storeCheckErrors, fmt.Errorf("DNS record %s in store has no FQDN", path))
				continue
			}
			if !equalFQDN(*stored.Fqdn, row.Endpoint.DNSName) {
				mismatchedZones.Insert(row.zonePath)
			}
		}
	}
	if mismatchedZones.Len() > 0 {
		changedZones = sets.List(mismatchedZones)
		storeCheckErrors = append(storeCheckErrors, &DNSZoneMismatchError{ZonePaths: changedZones})
	}
	if len(storeCheckErrors) > 0 {
		return false, errors.Join(storeCheckErrors...)
	}
	if len(toUpsert) == 0 && len(toRemove) == 0 {
		return false, planErr
	}

	toApply, syncErr := s.syncDnsRecordsInNSX(ctx, toUpsert, toRemove)
	var mismatch *DNSZoneMismatchError
	if errors.As(syncErr, &mismatch) {
		changedZones = mismatch.ZonePaths
	}

	// Apply whichever records were successfully processed to keep the local store in sync even on
	// partial realization failures; this prevents re-sending already-realized records next reconcile.
	if len(toApply) > 0 {
		if applyErr := s.DNSRecordStore.Apply(toApply); applyErr != nil {
			return false, errors.Join(planErr, syncErr, applyErr)
		}
	}
	return len(toApply) > 0, errors.Join(planErr, syncErr)
}

// syncDnsRecordsInNSX applies the batch and reads upserted records back from NSX.
// Successfully read records and deletions are returned even when another operation fails.
func (s *DNSRecordService) syncDnsRecordsInNSX(ctx context.Context, toUpsert, toRemove []*model.DnsRecord) ([]*model.DnsRecord, error) {
	removeOps := make([]*model.DnsRecord, 0, len(toRemove))
	for _, rec := range toRemove {
		cp := *rec
		cp.MarkedForDelete = common.Bool(true)
		removeOps = append(removeOps, &cp)
	}

	// Merge ops, ensuring deletes process first or aren't duplicated if upserting same path
	batch := append(append([]*model.DnsRecord(nil), toUpsert...), removeOps...)
	batch = dedupeRecordsByPath(batch) // In case of overlap, the last one in batch wins

	if len(batch) == 0 {
		return nil, nil
	}
	log.Info("Patching DnsRecord batch on NSX", "upsert", len(toUpsert), "remove", len(toRemove))
	if err := s.DnsRecordBuilder.PagingUpdateResources(ctx, batch, common.DefaultHAPIChildrenCount, s.NSXClient, nil); err != nil {
		return nil, err
	}
	if len(toUpsert) == 0 {
		return removeOps, nil
	}
	refreshed := make([]*model.DnsRecord, 0, len(toUpsert))
	var realizeErrs []error
	mismatchedZones := sets.New[string]()
	for _, rec := range toUpsert {
		orgID, projectID, recordID, perr := parseDnsRecordPolicyPath(*rec.Path)
		if perr != nil {
			log.Error(perr, "Failed to parse DnsRecord path, skipping record", "path", *rec.Path)
			realizeErrs = append(realizeErrs, perr)
			continue
		}
		var live model.DnsRecord
		var gerr error
		err := retry.OnError(util.NSXTRealizeRetry, func(err error) bool {
			if err == nil {
				return false
			}
			// 500087 is checked and handled at the top level retry loop
			if nsxApiErr, ok := err.(*nsxutil.NSXApiError); ok {
				if nsxApiErr.ErrorCode != nil && *nsxApiErr.ErrorCode == 500090 {
					// 500090 is returned when the object is requested before it is fully indexed/available
					return true
				}
			}
			return false
		}, func() error {
			live, gerr = s.NSXClient.DnsRecordsClient.Get(orgID, projectID, recordID)
			gerr = nsxutil.TransNSXApiError(gerr)
			// Return immediately if it's 500090 so the retry catches it
			return gerr
		})

		if err != nil {
			log.Error(err, "Failed to get realized DnsRecord from NSX", "Id", recordID)
			realizeErrs = append(realizeErrs, fmt.Errorf("failed to get record %s from NSX after realization: %w", recordID, err))
			continue
		}
		log.Debug("DnsRecord realized and refreshed", "Id", recordID)
		if live.Fqdn == nil || strings.TrimSpace(*live.Fqdn) == "" {
			realizeErrs = append(realizeErrs, fmt.Errorf("NSX record %s returned no FQDN", recordID))
			continue
		}
		if rec.Fqdn != nil && *rec.Fqdn != "" {
			if !equalFQDN(*live.Fqdn, *rec.Fqdn) {
				if rec.ZonePath != nil && *rec.ZonePath != "" {
					mismatchedZones.Insert(*rec.ZonePath)
				}
				realizeErrs = append(realizeErrs, fmt.Errorf("NSX record %s FQDN %q differs from desired %q", recordID, *live.Fqdn, *rec.Fqdn))
			}
		}
		lc := live
		refreshed = append(refreshed, &lc)
	}
	if mismatchedZones.Len() > 0 {
		realizeErrs = append(realizeErrs, &DNSZoneMismatchError{ZonePaths: sets.List(mismatchedZones)})
	}
	toApply := append(append([]*model.DnsRecord(nil), refreshed...), removeOps...)
	if len(realizeErrs) > 0 {
		log.Error(errors.Join(realizeErrs...), "Some DNS records failed reconciliation",
			"failed", len(realizeErrs), "succeeded", len(refreshed))
		return toApply, errors.Join(realizeErrs...)
	}
	return toApply, nil
}

func isRouteKind(kind string) bool {
	return k8sRouteKindSet.Has(kind)
}

// isRouteKindCompatible checks if both kind1 and kind2 belong to the route kind group (HTTPRoute, GRPCRoute, TLSRoute).
func isRouteKindCompatible(kind1, kind2 string) bool {
	return kind1 == kind2 || (k8sRouteKindSet.Has(kind1) && k8sRouteKindSet.Has(kind2))
}

// isRecordSharableWithContributors checks if existing rec is owned by a route kind that supports the contributor mechanism.
func isRecordSharableWithContributors(rec *model.DnsRecord) bool {
	owner, ok := resourceRefFromDNSRecord(rec)
	if !ok {
		return false
	}
	return isRouteKind(owner.Kind)
}

// isRouteTargetConsistent checks if incoming ep and owner match the parent gateway values of existing rec for adoption.
func isRouteTargetConsistent(rec *model.DnsRecord, ep *extdns.Endpoint, owner *ResourceRef, zonePath string) error {
	fqdn := strings.ToLower(ep.DNSName)
	recGw := gatewayIndexTagFromRecord(rec)
	epGw := strings.TrimSpace(ep.Labels[EndpointLabelParentGateway])
	if recGw != epGw {
		err := fmt.Errorf("FQDN %s parent gateway %s conflicts with existing record parent gateway %s in DNS zone %s", fqdn, epGw, recGw, zonePath)
		return err
	}
	return nil
}

// validateEndpointRowConflict checks whether an incoming endpoint can create or adopt a DNS record,
// or if it conflicts with an existing record in the store.
//
// Validation rules for shared DNS records:
//  1. Primary owner reconciliation (current owner == record primary owner):
//     - If the record has active contributors, changing the parent gateway is forbidden to prevent
//     gateway mismatch for contributors. Target IP changes (e.g. gateway IP updates) are allowed.
//  2. Contributor adoption flow (current owner != record primary owner):
//     - Contributor sharing is only supported for route resources (HTTPRoute, GRPCRoute, TLSRoute).
//     - The incoming resource and existing primary owner must be compatible route kinds.
//     - Both resources must be associated with the exact same parent Gateway.
//     - When valid, the incoming resource adopts the existing record as a contributor.
func (s *DNSRecordService) validateEndpointRowConflict(zonePath string, ep *extdns.Endpoint, recordName string, owner *ResourceRef) (*EndpointRow, error) {
	createdFor := resourceKindToCreatedFor(owner.Kind)
	if createdFor == "" {
		return nil, fmt.Errorf("unsupported resource kind %q for DNS record", owner.Kind)
	}
	fqdn := strings.ToLower(ep.DNSName)
	recTypeForIdx := strings.ToLower(strings.TrimSpace(ep.RecordType))
	idxKey := dnsRecordZonePathRecordNameIndexKey(zonePath, recordName, recTypeForIdx)
	recs := s.DNSRecordStore.GetByIndex(indexKeyDNSRecordZonePathRecordName, idxKey)
	log.Debug("Checking DNS record conflict", "fqdn", fqdn, "zone", zonePath, "type", recTypeForIdx, "existingCount", len(recs))
	currentNNKey := ownerNNIndexKeyForResourceRef(owner)
	if len(recs) == 0 {
		return NewEndpointRow(ep, zonePath, recordName), nil
	}

	// Always prefer the newest record for the index key if multiple exist somehow (which shouldn't happen)
	rec := recs[0]
	for _, r := range recs {
		if r.MarkedForDelete == nil || !*r.MarkedForDelete {
			rec = r
			break
		}
	}

	extRecValues := sortedCopyStrings(rec.RecordValues)
	newRecValues := sortedCopyStrings(ep.Targets)

	// Case 1: Reconciling resource is the primary owner of the existing record.
	if getDNSRecordOwnerNamespacedName(rec) == currentNNKey {
		row := NewEndpointRow(ep, zonePath, recordName)
		if isRecordSharableWithContributors(rec) {
			existingContribs := parseContributingOwnersFromRecord(rec)
			if len(existingContribs) > 0 {
				recGw := gatewayIndexTagFromRecord(rec)
				epGw := strings.TrimSpace(ep.Labels[EndpointLabelParentGateway])
				// Prevent gateway changes while other contributors are attached to this record.
				if recGw != epGw {
					err := fmt.Errorf("FQDN %s in DNS zone %s is taken by other resources: parent gateway changed from %s to %s", fqdn, zonePath, recGw, epGw)
					log.Error(err, "parent gateway changed during primary owner reconcile", "resource", currentNNKey)
					return nil, err
				}
				row.contributingOwnerKeys = existingContribs
			}
		}
		if !slices.Equal(extRecValues, newRecValues) {
			log.Info("DNS record targets changed", "fqdn", fqdn, "zone", zonePath, "resource", currentNNKey, "oldTargets", extRecValues, "newTargets", newRecValues)
		}
		return row, nil
	}

	// Case 2: Incoming resource is trying to adopt an existing record owned by another resource.
	effectiveOwner, ok := resourceRefFromDNSRecord(rec)
	if !ok {
		err := fmt.Errorf("FQDN %s has an existing DNS record with incomplete owner metadata in DNS zone %s", fqdn, zonePath)
		log.Error(err, "cannot adopt shared DNS record")
		return nil, err
	}

	primaryNN := getDNSRecordOwnerNamespacedName(rec)
	// Contributor sharing is restricted to route resources (non-route kinds like Service cannot be shared).
	if !isRecordSharableWithContributors(rec) {
		err := fmt.Errorf("contributor mechanism is only supported for route resources; FQDN %s is already owned by %s (%s) in DNS zone %s", fqdn, effectiveOwner.Kind, primaryNN, zonePath)
		log.Error(err, "cannot adopt DNS record for non-route kind")
		return nil, err
	}

	// Incoming resource and primary owner must be compatible route kinds.
	if !isRouteKindCompatible(owner.Kind, effectiveOwner.Kind) {
		err := fmt.Errorf("FQDN %s is not sharable between resources %s and %s in DNS zone %s", fqdn, effectiveOwner.Kind, owner.Kind, zonePath)
		log.Error(err, "cannot adopt DNS record between incompatible kinds")
		return nil, err
	}

	// Incoming resource and primary owner must belong to the exact same parent Gateway.
	if err := isRouteTargetConsistent(rec, ep, owner, zonePath); err != nil {
		log.Error(err, "parent gateway conflict for shared DNS record", "currentOwner", currentNNKey, "existingOwner", getDNSRecordOwnerNamespacedName(rec))
		return nil, err
	}

	log.Info("Adopting shared DNS record", "fqdn", fqdn, "zone", zonePath,
		"effectiveOwner", primaryNN, "currentOwner", currentNNKey)
	row := NewEndpointRow(ep, zonePath, recordName)
	row.effectiveOwner = effectiveOwner
	existingContributions := parseContributingOwnersFromRecord(rec)
	row.contributingOwnerKeys = mergeContributingOwnerKeys(existingContributions, currentNNKey, primaryNN)
	return row, nil
}

// classifyOwnerRemoval handles the three-way decision for a record that references deletedOwnerKey
// (either as primary or contributing owner) and appends to toDelete or toUpdate accordingly:
//   - primary owner, no contributors → mark for delete
//   - primary owner, has contributors → promote first contributor, append promoted record to toUpdate
//   - contributing owner → drop key from contributing tag, append updated record to toUpdate
func (s *DNSRecordService) classifyOwnerRemoval(rec *model.DnsRecord, deletedOwnerKey string, toDelete, toUpdate *[]*model.DnsRecord) error {
	contribs := parseContributingOwnersFromRecord(rec) // already sorted
	if getDNSRecordOwnerNamespacedName(rec) == deletedOwnerKey {
		if len(contribs) == 0 {
			cp := *rec
			cp.MarkedForDelete = common.Bool(true)
			*toDelete = append(*toDelete, &cp)
			return nil
		}
		upd, err := s.recordAfterPrimaryDeletePromotion(rec, contribs)
		if err != nil {
			return err
		}
		*toUpdate = append(*toUpdate, upd)
		return nil
	}
	upd, ok, err := recordAfterContributingRemoval(rec, deletedOwnerKey)
	if err != nil {
		return err
	}
	if ok {
		*toUpdate = append(*toUpdate, upd)
	}
	return nil
}

// applyDNSUpsertRows computes desired upserts and stale-owner removals under the
// record locks. On a desired-row error, it returns only the safe cleanup operations
// alongside the error. Every input row remains desired, including conflicting rows.
func (s *DNSRecordService) applyDNSUpsertRows(batch *AggregatedDNSEndpoints) ([]*model.DnsRecord, []*model.DnsRecord, error) {
	if batch.Owner == nil {
		if len(batch.Rows) > 0 {
			return nil, nil, fmt.Errorf("aggregated DNS batch has rows but Owner is nil")
		}
		return nil, nil, nil
	}
	log.Debug("Computing DNS record diff", "kind", batch.Owner.Kind,
		"namespace", batch.Owner.GetNamespace(), "name", batch.Owner.GetName(), "rows", len(batch.Rows))

	// Determine desired identities before validating any row. Dropping a conflicting
	// row from this set would incorrectly classify its existing record as stale.
	desiredPaths := make(map[string]struct{}, len(batch.Rows))
	for _, row := range batch.Rows {
		_, path, _ := getRecordIDAndPathAndType(row.nsxRecordName, row.RecordType, row.zonePath)
		desiredPaths[path] = struct{}{}
	}
	owner := batch.Owner
	ownerNNKey, ownedRecs := s.collectRecordsByOwner(owner.Kind, owner.GetNamespace(), owner.GetName())
	var retainedRecs, cleanupUpdates, toRemove []*model.DnsRecord
	for _, rec := range ownedRecs {
		if rec.Path == nil {
			continue
		}
		if _, desired := desiredPaths[*rec.Path]; desired {
			retainedRecs = append(retainedRecs, rec)
			continue
		}
		if err := s.classifyOwnerRemoval(rec, ownerNNKey, &toRemove, &cleanupUpdates); err != nil {
			return nil, nil, err
		}
	}
	if batch.RetainExistingOnly {
		return cleanupUpdates, toRemove, nil
	}

	desiredRecs := make([]*model.DnsRecord, 0, len(batch.Rows))
	for _, row := range batch.Rows {
		// Re-evaluate conflicts against the locked store to protect shared records.
		freshRow, err := s.validateEndpointRowConflict(row.zonePath, row.Endpoint, row.nsxRecordName, batch.Owner)
		if err != nil {
			log.Error(err, "conflict detected during upsert, applying only stale-owner cleanup", "fqdn", row.Endpoint.DNSName)
			return cleanupUpdates, toRemove, &DNSZoneValidationError{Msg: "DNS endpoint validation failed for FQDN is taken by other resource", Cause: err}
		}
		rec, err := s.BuildDnsRecord(batch.Owner, *freshRow)
		if err != nil {
			log.Error(err, "failed to build DNS record, applying only stale-owner cleanup", "fqdn", row.Endpoint.DNSName)
			return cleanupUpdates, toRemove, &DNSZoneValidationError{Msg: "DNS endpoint validation failed during record build", Cause: err}
		}
		if rec != nil {
			desiredRecs = append(desiredRecs, rec)
		}
	}

	toUpsert, _ := compareRecords(desiredRecs, retainedRecs)
	toUpsert = append(toUpsert, cleanupUpdates...)
	log.Debug("DNS record diff ready", "owner", ownerNNKey, "toUpsert", len(toUpsert), "toRemove", len(toRemove))
	return toUpsert, toRemove, nil
}

func (s *DNSRecordService) collectRecordsByOwner(ownerKind, ownerNamespace, ownerName string) (string, []*model.DnsRecord) {
	createdFor := resourceKindToCreatedFor(ownerKind)
	if createdFor == "" {
		return "", nil
	}
	ownerNNKey := dnsRecordOwnerKey(createdFor, dnsRecordOwnerNamespacedNameKey(ownerNamespace, ownerName))
	primRecs := s.DNSRecordStore.GetByOwnerResourceNamespacedName(ownerKind, ownerNamespace, ownerName)
	contribRecs := s.DNSRecordStore.ListRecordsReferencingContributingOwner(ownerNNKey)
	return ownerNNKey, dedupeRecordsByPath(slices.Concat(primRecs, contribRecs))
}

func (s *DNSRecordService) getInvolvedRecordLockKeysForOwner(kind, namespace, name string) []string {
	recordKeysToLock := make(map[string]struct{})
	_, ownedRecs := s.collectRecordsByOwner(kind, namespace, name)
	for _, rec := range ownedRecs {
		addRecordLockKeys(recordKeysToLock, rec)
		if rec.ZonePath != nil {
			recordKeysToLock[dnsZoneLockKey(*rec.ZonePath)] = struct{}{}
		}
	}

	var sortedRecordKeys []string
	for key := range recordKeysToLock {
		sortedRecordKeys = append(sortedRecordKeys, key)
	}
	slices.Sort(sortedRecordKeys)

	return sortedRecordKeys
}

// DeleteRecordByOwnerNN deletes or retags rows for kind/ns/name. Returns (storeMutated, err).
func (s *DNSRecordService) DeleteRecordByOwnerNN(ctx context.Context, kind, namespace, name string) (bool, error) {
	return s.DeleteRecordByOwnerNNIf(ctx, kind, namespace, name, nil)
}

// DeleteRecordByOwnerNNIf checks shouldDelete while holding the owner lock so
// garbage collection cannot delete a record reconciled after an earlier CR list.
func (s *DNSRecordService) DeleteRecordByOwnerNNIf(ctx context.Context, kind, namespace, name string, shouldDelete func(context.Context) (bool, error)) (bool, error) {
	return s.deleteRecordByOwnerNNIf(ctx, kind, namespace, name, shouldDelete, false)
}

// DeleteContributionsByOwnerNN removes only contributor references, leaving primary ownership intact.
func (s *DNSRecordService) DeleteContributionsByOwnerNN(ctx context.Context, kind, namespace, name string) (bool, error) {
	return s.deleteRecordByOwnerNNIf(ctx, kind, namespace, name, nil, true)
}

func (s *DNSRecordService) deleteRecordByOwnerNNIf(ctx context.Context, kind, namespace, name string, shouldDelete func(context.Context) (bool, error), contributionsOnly bool) (bool, error) {
	ownerKey := "owner/" + kind + "/" + namespace + "/" + name
	recordArbitrator.lock(ownerKey)
	defer recordArbitrator.unlock(ownerKey)
	if shouldDelete != nil {
		deleteRecord, err := shouldDelete(ctx)
		if err != nil || !deleteRecord {
			return false, err
		}
	}

	// Lock each logical record to prevent overlapping calculations and patches.
	sortedRecordKeys := s.getInvolvedRecordLockKeysForOwner(kind, namespace, name)

	// Acquire locks in a deterministic order to prevent deadlocks
	for _, key := range sortedRecordKeys {
		recordArbitrator.lock(key)
	}
	defer func() {
		// unlock in reverse order
		for i := len(sortedRecordKeys) - 1; i >= 0; i-- {
			recordArbitrator.unlock(sortedRecordKeys[i])
		}
	}()

	var toUpdate, toDelete []*model.DnsRecord
	var err error
	if contributionsOnly {
		key := dnsRecordOwnerKey(resourceKindToCreatedFor(kind), dnsRecordOwnerNamespacedNameKey(namespace, name))
		for _, rec := range s.DNSRecordStore.ListRecordsReferencingContributingOwner(key) {
			var updated *model.DnsRecord
			var changed bool
			updated, changed, err = recordAfterContributingRemoval(rec, key)
			if err != nil {
				break
			}
			if changed {
				toUpdate = append(toUpdate, updated)
			}
		}
	} else {
		toUpdate, toDelete, err = s.calculateRecordsForDeletion(kind, namespace, name)
	}
	if err != nil {
		return false, err
	}
	log.Debug("Classified DNS record removals", "kind", kind, "namespace", namespace, "name", name,
		"toDelete", len(toDelete), "toUpdate", len(toUpdate))

	cacheChanged := len(toDelete) > 0 || len(toUpdate) > 0
	if !cacheChanged {
		return false, nil
	}

	toApply, syncErr := s.syncDnsRecordsInNSX(ctx, toUpdate, toDelete)

	if len(toApply) > 0 {
		if applyErr := s.DNSRecordStore.Apply(toApply); applyErr != nil {
			return false, applyErr
		}
	}
	return len(toApply) > 0, syncErr
}

func (s *DNSRecordService) calculateRecordsForDeletion(kind, namespace, name string) (toUpdate []*model.DnsRecord, toDelete []*model.DnsRecord, err error) {
	deletedNNKey, all := s.collectRecordsByOwner(kind, namespace, name)
	if deletedNNKey == "" || len(all) == 0 {
		log.Debug("No owned DNS records found, skipping delete", "kind", kind, "namespace", namespace, "name", name)
		return nil, nil, nil
	}
	log.Info("Deleting DNS records for owner", "kind", kind, "namespace", namespace, "name", name, "count", len(all))

	for _, rec := range all {
		if err = s.classifyOwnerRemoval(rec, deletedNNKey, &toDelete, &toUpdate); err != nil {
			return nil, nil, err
		}
	}

	return toUpdate, toDelete, nil
}

func gatewayIndexTagFromRecord(rec *model.DnsRecord) string {
	return firstTagValue(rec.Tags, common.TagScopeDNSRecordGatewayIndexList)
}

// recordAfterPrimaryDeletePromotion returns the updated record when the primary owner is removed but contributors remain.
func (s *DNSRecordService) recordAfterPrimaryDeletePromotion(rec *model.DnsRecord, sortedContribNNKeys []string) (*model.DnsRecord, error) {
	promotedNN := sortedContribNNKeys[0]
	createdFor, ns, name, ok := parseOwnerNNIndexKey(promotedNN)
	if !ok {
		return nil, fmt.Errorf("invalid contributing owner key %q", promotedNN)
	}
	kind := resourceKindFromCreatedForTag(createdFor)
	if kind == "" {
		return nil, fmt.Errorf("unknown created-for tag in contributing owner key %q", promotedNN)
	}

	newOwner := &ResourceRef{Kind: kind, Object: &metav1.ObjectMeta{Namespace: ns, Name: name}}
	out := *rec
	var remaining []string
	if len(sortedContribNNKeys) > 1 {
		remaining = append(remaining, sortedContribNNKeys[1:]...)
	}
	tags, err := appendGatewayAndContributionTags(s.tagsForOwner(newOwner), gatewayIndexTagFromRecord(rec), remaining)
	if err != nil {
		return nil, err
	}
	out.Tags = tags
	out.MarkedForDelete = nil
	return &out, nil
}

// recordAfterContributingRemoval removes deletedNNKey from the contributing tag; returns (updatedRecord, changed, error).
func recordAfterContributingRemoval(rec *model.DnsRecord, deletedNNKey string) (*model.DnsRecord, bool, error) {
	keys := parseContributingOwnersFromRecord(rec)
	if !slices.Contains(keys, deletedNNKey) {
		return nil, false, nil
	}
	newContribKeys := slices.DeleteFunc(keys, func(k string) bool { return k == deletedNNKey })
	out := *rec
	tags, err := replaceContributingOwnersInTags(rec.Tags, newContribKeys)
	if err != nil {
		return nil, false, err
	}
	out.Tags = tags
	out.MarkedForDelete = nil
	return &out, true, nil
}

func dedupeRecordsByPath(recs []*model.DnsRecord) []*model.DnsRecord {
	seen := make(map[string]*model.DnsRecord)
	for _, r := range recs {
		if r == nil || r.Path == nil {
			continue
		}
		p := strings.TrimSpace(*r.Path)
		if p == "" {
			continue
		}
		seen[p] = r
	}
	out := make([]*model.DnsRecord, 0, len(seen))
	for _, r := range seen {
		out = append(out, r)
	}
	return out
}

// ListRecordOwnerResource returns owner namespaced names grouped by ResourceRef.Kind from the in-memory DNS record store.
func (s *DNSRecordService) ListRecordOwnerResource() map[string]sets.Set[types.NamespacedName] {
	return s.DNSRecordStore.GroupRecordsByResourceKind()
}

func (s *DNSRecordService) ListRecordContributors() map[string]sets.Set[types.NamespacedName] {
	return s.DNSRecordStore.groupOwnersByResourceKind(indexKeyDNSRecordContributingOwner)
}

// ListReferredGatewayNN returns Gateway NNs referenced by store index.
func (s *DNSRecordService) ListReferredGatewayNN() sets.Set[types.NamespacedName] {
	gatewaySet := sets.New[types.NamespacedName]()
	for elem := range s.DNSRecordStore.ListIndexFuncValues(indexKeyDNSRecordGatewayNN) {
		gwConfig := strings.Split(elem, "/")
		if len(gwConfig) < 2 {
			continue
		}
		gwNamespace, gwName := gwConfig[0], gwConfig[1]
		gatewaySet.Insert(types.NamespacedName{Namespace: gwNamespace, Name: gwName})
	}
	return gatewaySet
}

func getCluster(s *DNSRecordService) string {
	return s.NSXConfig.Cluster
}

// parseDnsRecordPolicyPath splits a Policy DnsRecord path into org, project, and record id.
func parseDnsRecordPolicyPath(path string) (orgID, projectID, recordID string, err error) {
	p := strings.TrimSpace(path)
	if p == "" {
		return "", "", "", fmt.Errorf("empty DnsRecord path")
	}
	matches := dnsRecordPathRe.FindStringSubmatch(p)
	if len(matches) != 4 {
		return "", "", "", fmt.Errorf("invalid DnsRecord path %q: expected /orgs/{org}/projects/{project}/dns-records/{record-id}", path)
	}
	orgID, projectID, recordID = matches[1], matches[2], matches[3]
	if strings.TrimSpace(recordID) == "" {
		return "", "", "", fmt.Errorf("empty record id in DnsRecord path %q", path)
	}
	return orgID, projectID, recordID, nil
}
