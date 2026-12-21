// Normal flow, then a peak 20x higher. The queue absorbs the peak.

import http from 'k6/http';
import { check } from 'k6';
import exec from 'k6/execution';
import { Counter } from 'k6/metrics';

const API = __ENV.API_URL || 'http://localhost:8080';
const BASE = Number(__ENV.BASE_RPS || 5);
const PEAK = BASE * 20;

// A retry that got a different donation back. Must stay 0.
const replayMismatch = new Counter('replay_mismatch');

export const options = {
  scenarios: {
    donations: {
      // Arrival rate: a slow API does not slow the traffic down.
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

  // 10% of clients retry: same donation, marked as a replay.
  if (exec.scenario.iterationInTest % 10 === 0 && res.status === 201) {
    const again = http.post(`${API}/donations`, body, { ...params, tags: { name: 'replay' } });
    const same = again.status === 200 && again.json('id') === res.json('id');
    check(again, { 'replay is the same donation (200)': () => same });
    if (!same) {
      replayMismatch.add(1);
    }
  }
}
