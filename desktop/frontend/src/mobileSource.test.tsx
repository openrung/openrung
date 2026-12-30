// Checks the assumptions the mobile source makes about react-native-web, with
// the real library and the real mobile module. The mobile repository tests
// these paths against a stubbed `document`, because react-native-web is not
// installed there.
import { subscribeBackPress } from '@mobile/src/native/backPress';
import { getSnapshot } from '@mobile/src/state/store';
import { startUpdateCheck } from '@mobile/src/state/updateCheck';
import { act, createElement } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { Modal, NativeModules, Text } from 'react-native-web';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import { installNativeModules } from './native/installNativeModules';
import {
  Map as MapView,
  retryFailedTileJson,
  TILEJSON_RETRY_FIRST_MS,
  TILEJSON_RETRY_MAX_MS,
} from './shims/maplibre';
import { Pressable } from './shims/reactNative';

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let host: HTMLElement;
let root: Root;

beforeEach(() => {
  host = document.createElement('div');
  document.body.appendChild(host);
  root = createRoot(host);
});

afterEach(() => {
  act(() => root.unmount());
  host.remove();
});

function pressEscape(): void {
  for (const type of ['keydown', 'keyup']) {
    document.dispatchEvent(new KeyboardEvent(type, { key: 'Escape', bubbles: true }));
  }
}

describe('Escape as the back gesture', () => {
  it('goes back when no modal is open', () => {
    const goBack = vi.fn(() => true);
    const unsubscribe = subscribeBackPress(goBack);
    pressEscape();
    unsubscribe();
    expect(goBack).toHaveBeenCalledTimes(1);
  });

  it('closes an open Modal instead of navigating behind it', () => {
    const goBack = vi.fn(() => true);
    const onRequestClose = vi.fn();
    const unsubscribe = subscribeBackPress(goBack);
    act(() =>
      root.render(
        createElement(Modal, { visible: true, onRequestClose }, createElement(Text, null, 'picker')),
      ),
    );

    pressEscape();
    unsubscribe();
    expect(onRequestClose).toHaveBeenCalledTimes(1);
    expect(goBack).not.toHaveBeenCalled();
  });
});

describe('a pressable row', () => {
  const onPress = vi.fn();
  const row = (props: Record<string, unknown>): HTMLElement => {
    act(() => root.render(createElement(Pressable, { onPress, ...props })));
    return host.firstElementChild as HTMLElement;
  };

  beforeEach(() => onPress.mockClear());

  it('tells screen readers the state the mobile source gives it', () => {
    const checked = row({ accessibilityRole: 'radio', accessibilityState: { checked: true } });
    expect(checked.getAttribute('aria-checked')).toBe('true');
    const unchecked = row({ accessibilityRole: 'radio', accessibilityState: { checked: false } });
    expect(unchecked.getAttribute('aria-checked')).toBe('false');
    const expanded = row({ accessibilityRole: 'button', accessibilityState: { expanded: true } });
    expect(expanded.getAttribute('aria-expanded')).toBe('true');
    const plain = row({ accessibilityRole: 'button' });
    expect(plain.hasAttribute('aria-checked')).toBe(false);
  });

  it.each(['radio', 'switch', 'tab'])('is pressed once by Space as a %s', role => {
    const element = row({ accessibilityRole: role });
    const space = { key: ' ', bubbles: true, cancelable: true };
    act(() => {
      element.dispatchEvent(new KeyboardEvent('keydown', space));
      element.dispatchEvent(new KeyboardEvent('keydown', { ...space, repeat: true }));
      element.dispatchEvent(new KeyboardEvent('keyup', space));
    });
    expect(onPress).toHaveBeenCalledTimes(1);
  });

  it('ignores Space while disabled', () => {
    const element = row({ accessibilityRole: 'switch', disabled: true });
    act(() => {
      element.dispatchEvent(new KeyboardEvent('keydown', { key: ' ', bubbles: true }));
    });
    expect(onPress).not.toHaveBeenCalled();
  });
});

describe('the map without WebGL', () => {
  it('renders an empty map instead of taking the app down', () => {
    // A webview whose GPU path is unavailable hands out no WebGL context.
    const getContext = vi.spyOn(HTMLCanvasElement.prototype, 'getContext').mockReturnValue(null);
    const warn = vi.spyOn(console, 'warn').mockImplementation(() => undefined);
    const mapStyle = { version: 8 as const, sources: {}, layers: [] };
    expect(() =>
      act(() => root.render(createElement(MapView, { mapStyle }, createElement(Text, null, 'child')))),
    ).not.toThrow();
    expect(warn).toHaveBeenCalled();
    warn.mockRestore();
    getContext.mockRestore();
  });
});

describe('a basemap whose TileJSON failed to load', () => {
  type ErrorListener = (event: { error?: unknown; sourceId?: string; tile?: unknown }) => void;
  const url = 'https://tiles.example/tiles.json';
  const mapStyle = {
    version: 8 as const,
    sources: {
      base: { type: 'vector' as const, url },
      nodes: { type: 'geojson' as const, data: { type: 'FeatureCollection' as const, features: [] } },
    },
    layers: [],
  };

  function fakeMap() {
    let listener: ErrorListener | null = null;
    const setUrl = vi.fn();
    const map = {
      on: vi.fn((_type: string, fn: ErrorListener) => {
        listener = fn;
      }),
      off: vi.fn(() => {
        listener = null;
      }),
      getSource: vi.fn(() => ({ setUrl })),
    };
    const fail = (event: Parameters<ErrorListener>[0]) => listener?.({ error: new Error('x'), ...event });
    return { map: map as unknown as Parameters<typeof retryFailedTileJson>[0], fail, setUrl };
  }

  beforeEach(() => {
    vi.useFakeTimers();
    vi.spyOn(console, 'error').mockImplementation(() => undefined);
  });
  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  it('refetches it with growing waits until it loads', () => {
    const { map, fail, setUrl } = fakeMap();
    retryFailedTileJson(map, mapStyle);

    fail({ sourceId: 'base' });
    fail({ sourceId: 'base' }); // a second report while a retry is pending adds nothing
    vi.advanceTimersByTime(TILEJSON_RETRY_FIRST_MS - 1);
    expect(setUrl).not.toHaveBeenCalled();
    vi.advanceTimersByTime(1);
    expect(setUrl).toHaveBeenCalledTimes(1);
    expect(setUrl).toHaveBeenCalledWith(url);

    fail({ sourceId: 'base' });
    vi.advanceTimersByTime(TILEJSON_RETRY_FIRST_MS);
    expect(setUrl).toHaveBeenCalledTimes(1);
    vi.advanceTimersByTime(TILEJSON_RETRY_FIRST_MS);
    expect(setUrl).toHaveBeenCalledTimes(2);

    for (let i = 0; i < 10; i++) {
      fail({ sourceId: 'base' });
      vi.advanceTimersByTime(TILEJSON_RETRY_MAX_MS);
    }
    expect(setUrl).toHaveBeenCalledTimes(12);
  });

  it('leaves failed tiles, sources without a TileJSON and unrelated errors alone', () => {
    const { map, fail, setUrl } = fakeMap();
    retryFailedTileJson(map, mapStyle);
    fail({ sourceId: 'base', tile: {} });
    fail({ sourceId: 'nodes' });
    fail({});
    vi.advanceTimersByTime(TILEJSON_RETRY_MAX_MS);
    expect(setUrl).not.toHaveBeenCalled();
  });

  it('stops retrying once the map is removed', () => {
    const { map, fail, setUrl } = fakeMap();
    const stop = retryFailedTileJson(map, mapStyle);
    fail({ sourceId: 'base' });
    stop();
    vi.advanceTimersByTime(TILEJSON_RETRY_MAX_MS);
    expect(setUrl).not.toHaveBeenCalled();
  });
});

describe('the update check in the desktop client', () => {
  it('reads the desktop section of a manifest the Go service fetched', async () => {
    // Unsigned, so the app offers the passive Settings row and nothing stronger.
    const payload = {
      schema: 1,
      generated_at: '2026-11-01T00:00:00Z',
      android: { latest: '0.0.1', min_supported: '0.0.0' },
      ios: { latest: '0.0.1', min_supported: '0.0.0' },
      desktop: { latest: '999.0.0', min_supported: '0.0.0' },
      promote: 'silent',
      notice: null,
    };
    const envelope = JSON.stringify({ schema: 1, payload_b64: btoa(JSON.stringify(payload)) });
    const FetchManifestCandidate = vi.fn(async (candidateUrl: string) => ({
      sourceUrl: candidateUrl,
      bodyJson: envelope,
    }));
    window.go = { vpnservice: { Service: { FetchManifestCandidate } as never } };
    window.runtime = { EventsOn: () => () => undefined } as never;
    installNativeModules();

    const stop = startUpdateCheck();
    try {
      await vi.waitFor(() => expect(getSnapshot().update.tier).toBe('available'));
      expect(getSnapshot().update.latestVersion).toBe('999.0.0');
      // Every candidate goes through the host, the GitHub asset included.
      expect(FetchManifestCandidate.mock.calls.map(([url]) => url)).toContain(
        'https://github.com/openrung/openrung-mobile-app/releases/latest/download/update-manifest.json',
      );
    } finally {
      stop();
      delete (NativeModules as Record<string, unknown>).OpenRungVpn;
      delete (NativeModules as Record<string, unknown>).OpenRungBroker;
      delete (NativeModules as Record<string, unknown>).OpenRungDesktop;
      delete window.go;
      delete window.runtime;
    }
  });
});
