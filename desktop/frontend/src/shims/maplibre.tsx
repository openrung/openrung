// Web implementation of the slice of @maplibre/maplibre-react-native that the
// mobile app uses (Map, Camera, GeoJSONSource, Layer), on maplibre-gl.
// Both libraries take the same MapLibre style spec, so the mobile map style,
// layer paint and layout objects pass through untouched.
//
// Layer paint/layout and the map style are applied once: the mobile app passes
// module-level constants for all of them.
import type { GeoJSON } from 'geojson';
import {
  GeoJSONSource as GlGeoJSONSource,
  Map as GlMap,
  setWorkerUrl,
  type LayerSpecification,
  type MapGeoJSONFeature,
  type MapMouseEvent,
  type StyleSpecification,
} from 'maplibre-gl';
// maplibre-gl locates its worker relative to its own module URL at runtime,
// which a bundler cannot see; have Vite bundle the worker and pass its URL.
import workerUrl from 'maplibre-gl/dist/maplibre-gl-worker.mjs?worker&url';
import {
  createContext,
  useContext,
  useEffect,
  useLayoutEffect,
  useRef,
  useState,
  type MutableRefObject,
  type ReactNode,
} from 'react';
import { View } from 'react-native-web';

setWorkerUrl(workerUrl);

export type { StyleSpecification };

export interface PressEventWithFeatures {
  features: MapGeoJSONFeature[];
}

interface CameraSettings {
  center?: [number, number];
  zoom?: number;
  minZoom?: number;
  maxZoom?: number;
}

interface MapContextValue {
  /** Null until the style has loaded and sources/layers can be added. */
  map: GlMap | null;
  /** Written by <Camera> before the map is created (child effects run first). */
  camera: MutableRefObject<CameraSettings>;
}

const MapContext = createContext<MapContextValue | null>(null);
const SourceContext = createContext<string | null>(null);

function useMapContext(): MapContextValue {
  const value = useContext(MapContext);
  if (value == null) {
    throw new Error('MapLibre components must be rendered inside <Map>');
  }
  return value;
}

/** Cleanup can run after the map itself was removed; that is not an error. */
function quietly(action: () => void): void {
  try {
    action();
  } catch {
    // The map is already gone, taking its sources, layers and markers with it.
  }
}

/** Wait before the first refetch of a source's TileJSON; it doubles per failure. */
export const TILEJSON_RETRY_FIRST_MS = 2_000;
/** Longest wait between refetches of a source's TileJSON. */
export const TILEJSON_RETRY_MAX_MS = 60_000;

/**
 * maplibre-gl fetches a source's TileJSON once: if that request fails, it
 * marks the source loaded and never asks again, so the basemap stays empty
 * until the app restarts. Refetch it with backoff until it loads. Failed tiles
 * (errors that name a tile) are left to maplibre-gl. Returns a cleanup.
 */
export function retryFailedTileJson(
  map: Pick<GlMap, 'on' | 'off' | 'getSource'>,
  mapStyle: StyleSpecification,
): () => void {
  const timers = new Map<string, ReturnType<typeof setTimeout>>();
  const delays = new Map<string, number>();
  const onError = (event: { error?: unknown; sourceId?: string; tile?: unknown }) => {
    // Listening replaces maplibre-gl's default report of unhandled errors.
    console.error(event.error);
    const id = event.sourceId;
    if (id == null || event.tile != null || timers.has(id)) {
      return;
    }
    const spec = mapStyle.sources[id];
    const url = spec != null && 'url' in spec ? spec.url : undefined;
    if (typeof url !== 'string') {
      return;
    }
    const delay = delays.get(id) ?? TILEJSON_RETRY_FIRST_MS;
    delays.set(id, Math.min(delay * 2, TILEJSON_RETRY_MAX_MS));
    timers.set(
      id,
      setTimeout(() => {
        timers.delete(id);
        // Vector and raster tile sources both refetch their TileJSON on setUrl.
        const source = map.getSource(id) as { setUrl?: (url: string) => unknown } | undefined;
        source?.setUrl?.(url);
      }, delay),
    );
  };
  map.on('error', onError);
  return () => {
    map.off('error', onError);
    timers.forEach(clearTimeout);
    timers.clear();
  };
}

interface MapProps {
  style?: unknown;
  mapStyle: StyleSpecification;
  accessibilityLabel?: string;
  children?: ReactNode;
  // Native gesture/ornament props are accepted and ignored.
  [nativeOnlyProp: string]: unknown;
}

function MapView({ style, mapStyle, accessibilityLabel, children }: MapProps) {
  const container = useRef<HTMLDivElement | null>(null);
  const camera = useRef<CameraSettings>({});
  const [map, setMap] = useState<GlMap | null>(null);

  useEffect(() => {
    if (container.current == null) {
      return;
    }
    let instance: GlMap;
    try {
      instance = new GlMap({
        container: container.current,
        style: mapStyle,
        ...camera.current,
        attributionControl: false,
        // Pan + zoom only, matching the mobile map (rotate/tilt stay off).
        dragRotate: false,
        pitchWithRotate: false,
        touchPitch: false,
      });
    } catch (error) {
      // No WebGL in this webview (some Linux GPU/driver combinations). The
      // map stays empty; the location list does not depend on it.
      console.warn('OpenRung: the map is unavailable in this webview', error);
      return;
    }
    instance.touchZoomRotate.disableRotation();
    const stopRetrying = retryFailedTileJson(instance, mapStyle);
    instance.once('load', () => setMap(instance));
    return () => {
      stopRetrying();
      setMap(null);
      instance.remove();
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps -- created once; see file header
  }, []);

  return (
    <View style={style} accessibilityLabel={accessibilityLabel}>
      <div ref={container} style={{ position: 'absolute', inset: 0 }} />
      <MapContext.Provider value={{ map, camera }}>{children}</MapContext.Provider>
    </View>
  );
}

export { MapView as Map };

interface CameraProps {
  initialViewState?: { center?: [number, number]; zoom?: number };
  minZoom?: number;
  maxZoom?: number;
  /** A camera stop: move to this center (zoom unchanged) whenever it changes. */
  center?: [number, number];
  /** Milliseconds the move to `center` takes. */
  duration?: number;
  // The native easing name is accepted and ignored: maplibre-gl eases by default.
  easing?: string;
}

export function Camera({ initialViewState, minZoom, maxZoom, center, duration }: CameraProps): null {
  const { map, camera } = useMapContext();
  // Layout effect: guaranteed to run before <Map>'s passive effect creates the map.
  useLayoutEffect(() => {
    camera.current = { ...initialViewState, minZoom, maxZoom };
  }, [camera, initialViewState, minZoom, maxZoom]);

  const [longitude, latitude] = center ?? [];
  useEffect(() => {
    if (map == null || longitude == null || latitude == null) {
      return;
    }
    map.easeTo({ center: [longitude, latitude], duration });
    // eslint-disable-next-line react-hooks/exhaustive-deps -- a stop is its center; duration rides along
  }, [map, longitude, latitude]);
  return null;
}

interface Hitbox {
  top: number;
  right: number;
  bottom: number;
  left: number;
}

interface GeoJSONSourceProps {
  id: string;
  data: GeoJSON;
  onPress?: (event: { nativeEvent: PressEventWithFeatures }) => void;
  hitbox?: Hitbox;
  children?: ReactNode;
}

export function GeoJSONSource({ id, data, onPress, hitbox, children }: GeoJSONSourceProps) {
  const { map } = useMapContext();
  const [ready, setReady] = useState(false);
  const latestData = useRef(data);
  latestData.current = data;
  const latestOnPress = useRef(onPress);
  latestOnPress.current = onPress;

  useEffect(() => {
    if (map == null) {
      return;
    }
    map.addSource(id, { type: 'geojson', data: latestData.current });
    setReady(true);
    return () => {
      setReady(false);
      quietly(() => {
        for (const layer of map.getStyle().layers) {
          if ('source' in layer && layer.source === id) {
            map.removeLayer(layer.id);
          }
        }
        map.removeSource(id);
      });
    };
  }, [map, id]);

  useEffect(() => {
    if (map == null || !ready) {
      return;
    }
    const source = map.getSource(id);
    if (source instanceof GlGeoJSONSource) {
      source.setData(data);
    }
  }, [map, ready, id, data]);

  const { top = 0, right = 0, bottom = 0, left = 0 } = hitbox ?? {};
  useEffect(() => {
    if (map == null || !ready) {
      return;
    }
    const featuresAt = (event: MapMouseEvent): MapGeoJSONFeature[] => {
      const layers = map
        .getStyle()
        .layers.filter(layer => 'source' in layer && layer.source === id)
        .map(layer => layer.id);
      if (layers.length === 0) {
        return [];
      }
      const { x, y } = event.point;
      return map.queryRenderedFeatures(
        [
          [x - left, y - top],
          [x + right, y + bottom],
        ],
        { layers },
      );
    };
    const onClick = (event: MapMouseEvent) => {
      const features = featuresAt(event);
      if (features.length > 0) {
        latestOnPress.current?.({ nativeEvent: { features } });
      }
    };
    // Desktop affordance the touch UI never needed: a pointer over tappable markers.
    const onMove = (event: MapMouseEvent) => {
      map.getCanvas().style.cursor = featuresAt(event).length > 0 ? 'pointer' : '';
    };
    map.on('click', onClick);
    map.on('mousemove', onMove);
    return () => {
      map.off('click', onClick);
      map.off('mousemove', onMove);
    };
  }, [map, ready, id, top, right, bottom, left]);

  return <SourceContext.Provider value={ready ? id : null}>{ready ? children : null}</SourceContext.Provider>;
}

interface LayerProps {
  id: string;
  type: 'circle' | 'symbol' | 'fill' | 'line';
  paint?: Record<string, unknown>;
  layout?: Record<string, unknown>;
}

export function Layer({ id, type, paint, layout }: LayerProps): null {
  const { map } = useMapContext();
  const source = useContext(SourceContext);

  useEffect(() => {
    if (map == null || source == null) {
      return;
    }
    map.addLayer({
      id,
      type,
      source,
      ...(paint != null ? { paint } : null),
      ...(layout != null ? { layout } : null),
    } as LayerSpecification);
    return () => {
      quietly(() => {
        if (map.getLayer(id) != null) {
          map.removeLayer(id);
        }
      });
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps -- paint/layout are constants; see file header
  }, [map, source, id, type]);

  return null;
}
