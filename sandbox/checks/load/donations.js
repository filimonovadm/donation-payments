// Load test for POST /donations: a normal flow, then a peak 20 times higher.
//
//   docker compose -f sandbox/infra/compose.yaml --profile load run --rm k6
//
// The API only writes the donation and its outbox row, so it should take
// the peak at a steady latency; the queue absorbs the rest and the workers
// catch up afterwards (watch "Waiting work" in Grafana).

import http from 'k6/http';
import { check } from 'k6';
import exec from 'k6/execution';
import { Counter } from 'k6/metrics';

const API = __ENV.API_URL || 'http://localhost:8080';
const BASE = Number(__ENV.BASE_RPS || 5);
const PEAK = BASE * 20;

// A repeated request (same key, same body) that did not get the same
// donation back. Must stay 0: that would be a double donation.
const replayMismatch = new Counter('replay_mismatch');

export const options = {
  scenarios: {
    donations: {
      // Arrival rate, not a number of users: requests keep coming at the
      // set rate even if the API slows down, like real traffic does.
      executor: 'ramping-arrival-rate',
      startRate: BASE,
      timeUnit: '1s',
      preAllocatedVUs: 50,
      maxVUs: 500,
      stages: [
        { target: BASE, duration: '1m' }, // normal flow
        { target: PEAK, duration: '30s' }, // the peak comes
        { target: PEAK, duration: '1m' }, // and holds
        { target: BASE, duration: '30s' }, // and goes
      ],
    },
  },
  thresholds: {
    http_req_failed: ['rate<0.01'],
    'http_req_duration{name:create}': ['p(95)<300'],
    replay_mismatch: ['count==0'],
  },
};

// One run ID for all VUs, so keys never clash with an earlier run.
export function setup() {
  return { run: `load-${Date.now()}` };
}

export default function (data) {
  const key = `${data.run}-${exec.scenario.iterationInTest}`;
  const params = {
    headers: { 'Content-Type': 'application/json', 'Idempotency-Key': key },
    tags: { name: 'create' },
  };
  const body = JSON.stringify({
    amount_minor: 100 + (exec.scenario.iterationInTest % 9900),
    currency: 'EUR',
    campaign_id: 'load',
  });

  const res = http.post(`${API}/donations`, body, params);
  check(res, { 'created (201)': (r) => r.status === 201 });

  // 10% of clients send the same request again, as a client does after a
  // lost answer. It must be the same donation, marked as a replay.
  if (exec.scenario.iterationInTest % 10 === 0 && res.status === 201) {
    const again = http.post(`${API}/donations`, body, { ...params, tags: { name: 'replay' } });
    const same = again.status === 200 && again.json('id') === res.json('id');
    check(again, { 'replay is the same donation (200)': () => same });
    if (!same) {
      replayMismatch.add(1);
    }
  }
}
