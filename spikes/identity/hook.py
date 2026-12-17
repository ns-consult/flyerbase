"""Blocking hook for the Kratos spike: denies any email containing "blocked"."""
import json, http.server
class H(http.server.BaseHTTPRequestHandler):
    def do_POST(s):
        b=json.loads(s.rfile.read(int(s.headers['content-length'])))
        em=b.get('identity',{}).get('traits',{}).get('email','')
        print(s.path, em, flush=True)
        if 'blocked' in em:
            s.send_response(403); s.send_header('content-type','application/json'); s.end_headers()
            s.wfile.write(json.dumps({"messages":[{"instance_ptr":"#/traits/email","messages":[{"id":123,"text":"blocked by beforeUserCreated","type":"error"}]}]}).encode()); return
        s.send_response(200); s.send_header('content-type','application/json'); s.end_headers(); s.wfile.write(b'{}')
http.server.HTTPServer(('127.0.0.1',9099),H).serve_forever()
