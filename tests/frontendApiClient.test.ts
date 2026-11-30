import { apiFetch, onUnauthorized } from '../frontend/src/utils/apiClient';

describe('Frontend apiFetch and Unauthorized Interceptor', () => {
  const originalFetch = global.fetch;

  afterEach(() => {
    global.fetch = originalFetch;
  });

  it('delegates to fetch and returns response', async () => {
    const mockResponse = new Response(JSON.stringify({ ok: true }), { status: 200 });
    global.fetch = jest.fn().mockResolvedValue(mockResponse);

    const res = await apiFetch('/api/terminal/hosts');
    expect(res.status).toBe(200);
    expect(global.fetch).toHaveBeenCalledWith('/api/terminal/hosts', undefined);
  });

  it('triggers onUnauthorized listener when status is 401 on protected endpoint', async () => {
    const mockResponse = new Response(JSON.stringify({ error: 'Unauthorized' }), { status: 401 });
    global.fetch = jest.fn().mockResolvedValue(mockResponse);

    const listener = jest.fn();
    const unsubscribe = onUnauthorized(listener);

    try {
      const res = await apiFetch('/api/terminal/files/list');
      expect(res.status).toBe(401);
      expect(listener).toHaveBeenCalledTimes(1);
    } finally {
      unsubscribe();
    }
  });

  it('does not trigger onUnauthorized listener for /api/auth/login or /api/auth/status', async () => {
    const mockResponse = new Response(JSON.stringify({ error: 'Bad credentials' }), { status: 401 });
    global.fetch = jest.fn().mockResolvedValue(mockResponse);

    const listener = jest.fn();
    const unsubscribe = onUnauthorized(listener);

    try {
      await apiFetch('/api/auth/login');
      await apiFetch('/api/auth/status');
      expect(listener).not.toHaveBeenCalled();
    } finally {
      unsubscribe();
    }
  });

  it('does not trigger onUnauthorized listener for proxied upstream endpoints returning 401', async () => {
    const mockResponse = new Response(JSON.stringify({ error: 'Upstream Unauthorized' }), { status: 401 });
    global.fetch = jest.fn().mockResolvedValue(mockResponse);

    const listener = jest.fn();
    const unsubscribe = onUnauthorized(listener);

    try {
      const reqRes = await apiFetch('/api/proxy/host-1/request?url=http://127.0.0.1:8080/api');
      expect(reqRes.status).toBe(401);
      await apiFetch('/api/admin/proxy/host-1/port/8080/login');
      expect(listener).not.toHaveBeenCalled();

      // Hub-level proxy management routes (e.g., /ports) must still trigger onUnauthorized
      await apiFetch('/api/proxy/host-1/ports');
      expect(listener).toHaveBeenCalledTimes(1);
    } finally {
      unsubscribe();
    }
  });

  it('unsubscribes listener cleanly', async () => {
    const mockResponse = new Response(JSON.stringify({ error: 'Unauthorized' }), { status: 401 });
    global.fetch = jest.fn().mockResolvedValue(mockResponse);

    const listener = jest.fn();
    const unsubscribe = onUnauthorized(listener);
    unsubscribe();

    await apiFetch('/api/terminal/hosts');
    expect(listener).not.toHaveBeenCalled();
  });
});
