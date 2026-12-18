// WebGL hero: a 3D paper plane flying over a field of flowing events.
// Loaded lazily by fb-anim.js, only when WebGL works, motion is allowed and
// the visitor has not asked to save data. The SVG flight stays as fallback.
import {
  AdditiveBlending, BufferAttribute, BufferGeometry, CatmullRomCurve3, Color, DoubleSide,
  EdgesGeometry, Euler, Group, Line, LineBasicMaterial, LineLoop, LineSegments, Mesh,
  PerspectiveCamera, Plane, PlaneGeometry, Points, Quaternion, Raycaster, Scene, ShaderMaterial,
  Vector2, Vector3, WebGLRenderer,
} from "three";

const CYAN = new Color(0x00c2ff);
const BLUE = new Color(0x3b82f6);
const INDIGO = new Color(0x5b3df5);

// The event field: a grid whose height is a sum of travelling waves.
const WAVE = `
  uniform float uTime;
  float wave(vec2 p) {
    return sin(p.x * 0.32 + uTime * 0.9) * 0.55
         + sin(p.y * 0.45 - uTime * 0.6) * 0.40
         + sin((p.x + p.y) * 0.18 + uTime * 0.35) * 0.65;
  }`;

function fieldMaterial(points) {
  return new ShaderMaterial({
    transparent: true, depthWrite: false, blending: AdditiveBlending,
    uniforms: { uTime: { value: 0 }, uA: { value: CYAN }, uB: { value: INDIGO }, uScale: { value: 1 } },
    vertexShader: `${WAVE}
      uniform float uScale;
      varying float vH; varying float vFade;
      void main() {
        vec3 p = position;
        float h = wave(p.xy);
        p.z += h;
        vH = h;
        vec4 mv = modelViewMatrix * vec4(p, 1.0);
        vFade = smoothstep(46.0, 8.0, -mv.z) * smoothstep(30.0, 16.0, abs(p.x));
        gl_Position = projectionMatrix * mv;
        ${points ? "gl_PointSize = uScale * (2.0 + h * 1.4) * (14.0 / -mv.z);" : ""}
      }`,
    fragmentShader: `
      uniform vec3 uA; uniform vec3 uB;
      varying float vH; varying float vFade;
      void main() {
        ${points ? "float d = length(gl_PointCoord - 0.5); if (d > 0.5) discard; float a = smoothstep(0.5, 0.0, d);" : "float a = 0.22;"}
        vec3 c = mix(uB, uA, smoothstep(-1.2, 1.4, vH));
        gl_FragColor = vec4(c, a * vFade * ${points ? "0.9" : "1.0"});
      }`,
  });
}

// A folded paper dart: two wings and a keel, flat shaded by vertex colour.
function paperPlane() {
  const nose = [0, 0, 1.7];
  const lt = [-1.15, 0.16, -1.1], rt = [1.15, 0.16, -1.1];
  const lf = [-0.2, 0.14, -1.1], rf = [0.2, 0.14, -1.1];
  const keel = [0, -0.5, -1.0];
  const tris = [
    [nose, lf, lt], [nose, rt, rf],      // wings
    [nose, keel, lf], [nose, rf, keel],  // keel
  ];
  const pos = [], col = [];
  const shade = [1.0, 0.92, 0.55, 0.7];
  tris.forEach((t, i) => t.forEach((v) => {
    pos.push(...v);
    const k = (v[2] + 1.1) / 2.8;               // 0 at the tail, 1 at the nose
    const c = INDIGO.clone().lerp(CYAN, k).multiplyScalar(shade[i]);
    col.push(c.r, c.g, c.b);
  }));
  const g = new BufferGeometry();
  g.setAttribute("position", new BufferAttribute(new Float32Array(pos), 3));
  g.setAttribute("color", new BufferAttribute(new Float32Array(col), 3));
  const body = new Mesh(g, new ShaderMaterial({
    side: DoubleSide, transparent: true, vertexColors: true,
    vertexShader: "varying vec3 vC; void main(){ vC = color; gl_Position = projectionMatrix * modelViewMatrix * vec4(position,1.0); }",
    fragmentShader: "varying vec3 vC; void main(){ gl_FragColor = vec4(vC * 0.55 + vec3(0.02,0.04,0.12), 0.92); }",
  }));
  const edges = new LineSegments(new EdgesGeometry(g, 1), new LineBasicMaterial({ color: 0x9fe8ff, transparent: true, opacity: 0.95 }));
  const group = new Group();
  group.add(body, edges);
  return group;
}

// Grid cell edges as line segments, so the wave shader can bend them.
function gridLines(w, h, nx, ny) {
  const v = [];
  const X = (i) => -w / 2 + (w * i) / nx, Y = (j) => -h / 2 + (h * j) / ny;
  for (let j = 0; j <= ny; j++) for (let i = 0; i < nx; i++) v.push(X(i), Y(j), 0, X(i + 1), Y(j), 0);
  for (let i = 0; i <= nx; i++) for (let j = 0; j < ny; j++) v.push(X(i), Y(j), 0, X(i), Y(j + 1), 0);
  const g = new BufferGeometry();
  g.setAttribute("position", new BufferAttribute(new Float32Array(v), 3));
  return g;
}

function hexRing(r, opacity) {
  const pts = [];
  for (let i = 0; i < 6; i++) pts.push(new Vector3(Math.cos((i / 6) * Math.PI * 2) * r, 0, Math.sin((i / 6) * Math.PI * 2) * r));
  return new LineLoop(new BufferGeometry().setFromPoints(pts), new LineBasicMaterial({ color: 0x00c2ff, transparent: true, opacity, blending: AdditiveBlending }));
}

export function start(hero) {
  const canvas = hero.querySelector(".fb-hero__gl");
  const anchor = hero.querySelector(".fb-flight");
  let renderer;
  try {
    renderer = new WebGLRenderer({ canvas, alpha: true, antialias: true, powerPreference: "high-performance" });
  } catch (e) { return false; }
  const small = () => hero.clientWidth < 992;
  const dpr = () => Math.min(window.devicePixelRatio || 1, small() ? 1.5 : 2);

  const scene = new Scene();
  const camera = new PerspectiveCamera(42, 1, 0.1, 100);
  camera.position.set(0, 1.4, 10);
  const look = new Vector3(0, 0.2, 0);

  // Event field
  const seg = small() ? [70, 44] : [130, 80];
  const grid = new PlaneGeometry(64, 44, seg[0], seg[1]);
  const field = new Group();
  const pm = fieldMaterial(true), lm = fieldMaterial(false);
  field.add(new Points(grid, pm));
  const wire = new LineSegments(gridLines(64, 44, 32, 22), lm);
  field.add(wire);
  field.rotation.x = -Math.PI / 2;
  field.position.set(0, -2.6, -12);
  scene.add(field);

  // Plane, landing pad, flight path
  const plane = paperPlane();
  scene.add(plane);
  const pad = new Group();
  [1.5, 1.05, 0.6].forEach((r, i) => { const h = hexRing(r, 0.75 - i * 0.2); h.position.y = -i * 0.22; pad.add(h); });
  scene.add(pad);

  const N = 120;
  const trails = [0, 1, 2].map((i) => {
    const g = new BufferGeometry();
    g.setAttribute("position", new BufferAttribute(new Float32Array(N * 3), 3));
    const l = new Line(g, new LineBasicMaterial({ color: i ? 0x5b7cff : 0x00c2ff, transparent: true, opacity: [0.9, 0.45, 0.25][i], blending: AdditiveBlending }));
    l.frustumCulled = false;
    scene.add(l);
    return l;
  });
  const EV = 14;
  const evGeo = new BufferGeometry();
  evGeo.setAttribute("position", new BufferAttribute(new Float32Array(EV * 3), 3));
  const events = new Points(evGeo, new ShaderMaterial({
    transparent: true, depthWrite: false, blending: AdditiveBlending,
    uniforms: { uScale: { value: 1 } },
    vertexShader: "uniform float uScale; void main(){ vec4 mv = modelViewMatrix * vec4(position,1.0); gl_Position = projectionMatrix * mv; gl_PointSize = uScale * 90.0 / -mv.z; }",
    fragmentShader: "void main(){ float d = length(gl_PointCoord-0.5); if(d>0.5) discard; gl_FragColor = vec4(0.6,0.93,1.0, smoothstep(0.5,0.0,d)); }",
  }));
  events.frustumCulled = false;
  scene.add(events);

  let curve, home = new Vector3(3.2, 0.9, 0), scale = 1;
  const ray = new Raycaster(), zPlane = new Plane(new Vector3(0, 0, 1), 0), tmp = new Vector3();

  function layout() {
    const w = hero.clientWidth, h = hero.clientHeight;
    renderer.setPixelRatio(dpr());
    renderer.setSize(w, h, false);
    camera.aspect = w / h;
    camera.updateProjectionMatrix();
    camera.lookAt(look);
    camera.updateMatrixWorld();
    pm.uniforms.uScale.value = events.material.uniforms.uScale.value = renderer.getPixelRatio() * (h / 700);
    // Put the plane where the SVG illustration sits in the layout.
    const hr = hero.getBoundingClientRect(), ar = anchor.getBoundingClientRect();
    const nx = ((ar.left + ar.width * 0.58 - hr.left) / hr.width) * 2 - 1;
    const ny = -(((ar.top + ar.height * 0.42 - hr.top) / hr.height) * 2 - 1);
    ray.setFromCamera(new Vector2(nx, ny), camera);
    if (ray.ray.intersectPlane(zPlane, tmp)) home.copy(tmp);
    scale = small() ? 0.62 : 1;
    plane.scale.setScalar(scale);
    pad.scale.setScalar(scale);
    pad.position.set(home.x + 0.2 * scale, home.y - 1.5 * scale, home.z);
    curve = new CatmullRomCurve3([
      new Vector3(home.x - 13, home.y - 3.2, -9),
      new Vector3(home.x - 7.5, home.y - 2.6, -3),
      new Vector3(home.x - 3.6, home.y - 1.2, 1.2),
      new Vector3(home.x - 1.2, home.y - 0.2, 0.6),
      home.clone(),
    ], false, "catmullrom", 0.5);
  }
  layout();

  const pointer = new Vector2(), eased = new Vector2();
  window.addEventListener("pointermove", (e) => {
    pointer.set((e.clientX / window.innerWidth) * 2 - 1, (e.clientY / window.innerHeight) * 2 - 1);
  }, { passive: true });
  let resizeT;
  window.addEventListener("resize", () => { clearTimeout(resizeT); resizeT = setTimeout(layout, 150); });

  const ease = (t) => 1 - Math.pow(1 - t, 3);
  const p = new Vector3(), ahead = new Vector3(), zAxis = new Vector3(0, 0, 1);
  const hoverE = new Euler(), hoverQ = new Quaternion(), rollQ = new Quaternion();
  let t0 = null, running = false, raf = 0;

  function frame(now) {
    raf = requestAnimationFrame(frame);
    if (t0 === null) t0 = now;
    const t = (now - t0) / 1000;
    pm.uniforms.uTime.value = lm.uniforms.uTime.value = t;
    eased.lerp(pointer, 0.05);

    // Flight in over 2.6 s, then hover and bank with the pointer.
    const k = Math.min(t / 2.6, 1), u = ease(k);
    curve.getPoint(u, p);
    if (k < 1) {
      curve.getPoint(Math.min(u + 0.02, 1), ahead);
      plane.position.copy(p);
      plane.lookAt(ahead);
      plane.rotateZ(Math.sin(u * Math.PI) * -0.9);
    } else {
      const bob = Math.sin(t * 1.4) * 0.12 * scale;
      p.set(home.x + eased.x * 0.25, home.y + bob - eased.y * 0.15, home.z);
      plane.position.lerp(p, 0.12);
      hoverE.set(-0.55 + eased.y * 0.3 + Math.sin(t * 1.4 + 1) * 0.05, 1.05 + eased.x * 0.5, 0.0, "YXZ");
      hoverQ.setFromEuler(hoverE);
      rollQ.setFromAxisAngle(zAxis, 0.35 - eased.x * 0.4 + Math.sin(t * 0.9) * 0.06);
      hoverQ.multiply(rollQ);
      plane.quaternion.slerp(hoverQ, 0.07);
    }

    // Trails: the path drawn so far, three strands.
    trails.forEach((l, i) => {
      const a = l.geometry.attributes.position;
      for (let j = 0; j < N; j++) {
        curve.getPoint((j / (N - 1)) * u, ahead);
        const wob = Math.sin(j * 0.25 + t * 2 + i * 2.1) * 0.05 * i;
        a.setXYZ(j, ahead.x - i * 0.12, ahead.y - i * 0.16 + wob, ahead.z - i * 0.1);
      }
      a.needsUpdate = true;
    });
    // Events ride the trail toward the plane.
    const ea = evGeo.attributes.position;
    for (let j = 0; j < EV; j++) {
      const s = ((t * 0.16 + j / EV) % 1) * u;
      curve.getPoint(s, ahead);
      ea.setXYZ(j, ahead.x, ahead.y, ahead.z);
    }
    ea.needsUpdate = true;

    pad.rotation.y = t * 0.35;
    pad.children.forEach((h, i) => { h.material.opacity = (0.75 - i * 0.2) * (0.6 + 0.4 * Math.sin(t * 2 - i)) * Math.min(k * 1.2, 1); });

    camera.position.x = eased.x * 0.7;
    camera.position.y = 1.4 - eased.y * 0.35;
    camera.lookAt(look);
    renderer.render(scene, camera);
  }

  const api = {
    play() { if (!running) { running = true; raf = requestAnimationFrame(frame); } },
    pause() { running = false; cancelAnimationFrame(raf); },
  };
  canvas.addEventListener("webglcontextlost", (e) => { e.preventDefault(); api.pause(); hero.classList.remove("has-3d"); });
  hero.classList.add("has-3d");
  return api;
}

window.fb3d = { start };
