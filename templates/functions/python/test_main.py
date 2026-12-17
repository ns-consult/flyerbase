import threading
import unittest
import urllib.error
import urllib.request

import main

HEADERS = {
    "ce-specversion": "1.0", "ce-id": "01MA26QH58CQ8NBNTF9KGEM51Z",
    "ce-source": "//flyerbase/projects/demo/envs/dev/databases/default",
    "ce-type": "dev.flyerbase.document.v1.created", "ce-subject": "documents/events/e1",
    "ce-authtype": "user", "ce-authid": "alice", "ce-hops": "0", "Content-Type": "application/json",
}


class FunctionTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.server = main.serve(0)
        cls.url = f"http://127.0.0.1:{cls.server.server_address[1]}/"
        threading.Thread(target=cls.server.serve_forever, daemon=True).start()

    @classmethod
    def tearDownClass(cls):
        cls.server.shutdown()

    def post(self, body, headers=HEADERS):
        req = urllib.request.Request(self.url, data=body.encode(), headers=headers, method="POST")
        try:
            with urllib.request.urlopen(req) as resp:
                return resp.status
        except urllib.error.HTTPError as e:
            return e.code

    def test_acknowledges_event(self):
        self.assertEqual(self.post('{"new": {"title": "Jazz night"}}'), 204)

    def test_rejects_non_object_data(self):
        self.assertEqual(self.post('"just a string"'), 400)

    def test_rejects_non_cloudevent(self):
        self.assertEqual(self.post("{}", headers={"Content-Type": "application/json"}), 400)


if __name__ == "__main__":
    unittest.main()
