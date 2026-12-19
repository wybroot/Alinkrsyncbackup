"""Offline S3 API contracts. Run with /usr/bin/python3 -B -m unittest discover -s internal/backup."""
import io
import unittest

import boto3
from botocore.exceptions import ClientError
from botocore.stub import Stubber

import s3


class ArchiveObjects(unittest.TestCase):
    def setUp(self):
        self.api = boto3.client("s3", region_name="us-east-1",
                                aws_access_key_id="fixture", aws_secret_access_key="fixture")
        self.stub = Stubber(self.api)
        self.stub.activate()
        self.addCleanup(self.stub.deactivate)
        self.addCleanup(self.stub.assert_no_pending_responses)
        self.cfg = {"Bucket": "test", "Root": "vault"}
        self.key = {"Bucket": "test", "Key": "vault/part"}

    def request(self, op, name="part"):
        return s3.run(self.api, self.cfg, op, name, 3, io.BytesIO(b"abc"), io.BytesIO())

    def test_inventory_pages_only_contain_commit_ids(self):
        args = {"Bucket": "test", "Prefix": "vault/", "Delimiter": "/"}
        names = ["a" * 32 + ".commit", "b" * 32 + ".commit"]
        self.stub.add_response("list_objects_v2", {
            "Contents": [{"Key": "vault/" + names[0]}, {"Key": "vault/other.index"}],
            "IsTruncated": True, "NextContinuationToken": "next",
        }, args)
        self.stub.add_response("list_objects_v2", {
            "Contents": [{"Key": "vault/" + names[1]}, {"Key": "vault/sub/" + names[0]}],
            "IsTruncated": False,
        }, dict(args, ContinuationToken="next"))
        output = io.BytesIO()
        self.assertEqual(s3.run(self.api, self.cfg, "list", "", 0, io.BytesIO(), output), 0)
        self.assertEqual(output.getvalue().decode().splitlines(), names)

    def test_conditional_create(self):
        args = dict(self.key, IfNoneMatch="*", Body=b"abc")
        self.stub.add_response("put_object", {}, args)
        self.stub.add_client_error("put_object", "PreconditionFailed",
                                   http_status_code=412, expected_params=args)
        self.assertEqual(self.request("put"), 0)
        self.assertEqual(self.request("put"), 45)

    def test_only_missing_is_absent(self):
        self.stub.add_client_error("get_object", "NoSuchKey", http_status_code=404)
        self.assertEqual(self.request("get"), 44)
        for code in ("AccessDenied", "SlowDown", "NoSuchBucket"):
            self.stub.add_client_error("get_object", code, expected_params=self.key)
            with self.assertRaises(ClientError):
                self.request("get")

    def test_truncated_and_oversized(self):
        for data in (b"a", b"abcd"):
            self.stub.add_response("get_object", {"ContentLength": 3, "Body": io.BytesIO(data)}, self.key)
            with self.assertRaises(ValueError):
                self.request("get")

    def test_probe_cleanup_respects_version_and_lock(self):
        with self.assertRaises(ValueError):
            self.request("delete", "point.commit")
        args = dict(self.key, Key="vault/probe-x")
        self.stub.add_response("head_object", {"VersionId": "V1"}, args)
        self.stub.add_client_error("delete_object", "AccessDenied", http_status_code=403,
                                   expected_params=dict(args, VersionId="V1"))
        with self.assertRaises(ClientError):
            self.request("delete", "probe-x")
