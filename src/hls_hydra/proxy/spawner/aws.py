"""AWS EC2 spawner (boto3, sync-wrapped in executor)."""
from __future__ import annotations
import asyncio
import logging
from hls_hydra.proxy.spawner.base import CloudSpawner, BOOTSTRAP_SCRIPT
from hls_hydra.proxy.models import ProxyConfig

logger = logging.getLogger(__name__)


class AWSSpawner(CloudSpawner):
    def _get_client(self):
        import boto3
        return boto3.client(
            "ec2",
            region_name=self._settings.aws_region,
            aws_access_key_id=self._settings.aws_access_key_id.get_secret_value() if self._settings.aws_access_key_id else None,
            aws_secret_access_key=self._settings.aws_secret_access_key.get_secret_value() if self._settings.aws_secret_access_key else None,
        )

    async def spawn(self, count: int, region: str = "us-east-1") -> list[ProxyConfig]:
        if not self._settings.aws_access_key_id:
            raise ValueError("AWS_ACCESS_KEY_ID not configured")

        def _spawn_sync():
            ec2 = self._get_client()
            # Ensure security group exists
            sg_id = self._ensure_security_group(ec2)
            resp = ec2.run_instances(
                ImageId="ami-0c55b159cbfafe1f0",  # Amazon Linux 2
                InstanceType="t3.micro",
                MinCount=count,
                MaxCount=count,
                UserData=BOOTSTRAP_SCRIPT,
                SecurityGroupIds=[sg_id],
                TagSpecifications=[{
                    "ResourceType": "instance",
                    "Tags": [{"Key": "Name", "Value": "hydra-proxy"}]
                }],
            )
            instance_ids = [i["InstanceId"] for i in resp["Instances"]]
            # Wait for running
            waiter = ec2.get_waiter("instance_running")
            waiter.wait(InstanceIds=instance_ids)
            # Get IPs
            desc = ec2.describe_instances(InstanceIds=instance_ids)
            configs = []
            for reservation in desc["Reservations"]:
                for inst in reservation["Instances"]:
                    configs.append(ProxyConfig(
                        ip=inst.get("PublicIpAddress", ""),
                        port=3128, proxy_type="http",
                        cloud_provider="aws",
                        cloud_instance_id=inst["InstanceId"],
                        region=region,
                    ))
            return configs

        return await asyncio.get_event_loop().run_in_executor(None, _spawn_sync)

    def _ensure_security_group(self, ec2) -> str:
        try:
            resp = ec2.describe_security_groups(GroupNames=["hydra-proxy"])
            return resp["SecurityGroups"][0]["GroupId"]
        except Exception:
            resp = ec2.create_security_group(
                GroupName="hydra-proxy",
                Description="HLS Hydra proxy instances"
            )
            sg_id = resp["GroupId"]
            ec2.authorize_security_group_ingress(
                GroupId=sg_id,
                IpPermissions=[{
                    "IpProtocol": "tcp",
                    "FromPort": 3128, "ToPort": 3128,
                    "IpRanges": [{"CidrIp": "0.0.0.0/0"}]
                }]
            )
            return sg_id

    async def destroy(self, instance_ids: list[str]) -> None:
        def _destroy():
            ec2 = self._get_client()
            ec2.terminate_instances(InstanceIds=instance_ids)
        await asyncio.get_event_loop().run_in_executor(None, _destroy)

    async def list_active(self) -> list[ProxyConfig]:
        def _list():
            ec2 = self._get_client()
            resp = ec2.describe_instances(Filters=[
                {"Name": "tag:Name", "Values": ["hydra-proxy"]},
                {"Name": "instance-state-name", "Values": ["running"]},
            ])
            result = []
            for r in resp["Reservations"]:
                for i in r["Instances"]:
                    if ip := i.get("PublicIpAddress"):
                        result.append(ProxyConfig(ip=ip, port=3128, cloud_provider="aws",
                                                  cloud_instance_id=i["InstanceId"]))
            return result
        return await asyncio.get_event_loop().run_in_executor(None, _list)
