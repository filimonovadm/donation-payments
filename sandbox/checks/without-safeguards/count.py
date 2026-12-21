#!/usr/bin/env python3
"""Counts what one chaos run did to each donor, from the provider's charges.

Usage: count.py <key prefix printed by chaos.py>
A donor is one client Idempotency-Key; a patched version may add "#..."
to the keys it stores or sends, so keys are compared up to "#".
"""
import collections, json, subprocess, sys, urllib.request

prefix = sys.argv[1]
charges = json.load(urllib.request.urlopen("http://localhost:8091/charges"))
rows = subprocess.run(
    ["docker", "exec", "donations-postgres", "psql", "-U", "donation", "-d", "donation", "-tAF|", "-c",
     f"SELECT idempotency_key, status, amount_minor FROM donations WHERE idempotency_key LIKE '{prefix}%'"],
    capture_output=True, text=True, check=True).stdout.split()

def donor(key): return key.split("#")[0]

records, statuses, amount = collections.Counter(), collections.defaultdict(list), {}
for r in rows:
    k, st, a = r.split("|")
    records[donor(k)] += 1; statuses[donor(k)].append(st); amount[donor(k)] = int(a)
paid = collections.Counter()
for c in charges:
    if donor(c["key"]).startswith(prefix) and c["status"] == "succeeded":
        paid[donor(c["key"])] += 1

donors = list(records)
twice = [k for k in donors if paid[k] > 1]
out = {
    "donors": len(donors),
    "donated_eur": round(sum(amount.values()) / 100),
    "donation_records": sum(records.values()),
    "donors_with_two_or_more_records": sum(1 for k in donors if records[k] > 1),
    "donors_charged_more_than_once": len(twice),
    "extra_charges": sum(paid[k] - 1 for k in twice),
    "overcharged_eur": round(sum((paid[k] - 1) * amount[k] for k in twice) / 100),
    "charged_but_not_shown_as_paid": sum(1 for k in donors if paid[k] and "succeeded" not in statuses[k]),
    "shown_as_paid_but_not_charged": sum(1 for k in donors if not paid[k] and "succeeded" in statuses[k]),
    "records_without_final_result": sum(s in ("pending", "unknown") for k in donors for s in statuses[k]),
}
print(json.dumps(out))
