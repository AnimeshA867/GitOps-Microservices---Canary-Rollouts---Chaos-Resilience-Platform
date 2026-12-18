import http from 'k6/http';
import { check, sleep } from 'k6';
import { Counter, Rate } from 'k6/metrics';

const TARGET_URL = __ENV.TARGET_URL || 'http://127.0.0.1:8880';

const responsesV1 = new Counter('responses_v1');
const responsesV2 = new Counter('responses_v2');
const error5xxRate = new Rate('http_5xx_rate');

export const options = {
  vus: Number(__ENV.VUS || 5),
  duration: __ENV.DURATION || '4m',
  thresholds: {
    // Expect overall error rate to stay low even during a bad canary because Flagger aborts at 10-20% weight
    http_5xx_rate: ['rate<0.05'],
    http_req_duration: ['p(95)<500'],
  },
};

export default function () {
  let res;

  if (Math.random() < 0.7) {
    res = http.get(`${TARGET_URL}/api/jobs`, {
      tags: { endpoint: 'get_jobs' },
    });
    check(res, {
      'GET /api/jobs is 200': (r) => r.status === 200,
    });
  } else {
    const payload = JSON.stringify({ payload: `k6-vu${__VU}-iter${__ITER}` });
    res = http.post(`${TARGET_URL}/api/jobs`, payload, {
      headers: { 'Content-Type': 'application/json' },
      tags: { endpoint: 'post_jobs' },
    });
    check(res, {
      'POST /api/jobs is 201': (r) => r.status === 201,
    });
  }

  const version = res.headers['X-App-Version'] || res.headers['x-app-version'] || 'unknown';
  if (version === 'v1') {
    responsesV1.add(1);
  } else if (version === 'v2') {
    responsesV2.add(1);
  }

  error5xxRate.add(res.status >= 500);
  sleep(0.25);
}
