set -euo pipefail
sudo apt-get update -qq
sudo apt-get install -y rsync openssh-client openssh-sftp-server python3-pip
# The embedded S3 adapter runs /usr/bin/python3 -I. Install the SDK into the
# disposable runner's system search path, including support for IfNoneMatch.
sudo /usr/bin/python3 -m pip install --break-system-packages --target /usr/local/lib/python3.12/dist-packages boto3==1.40.72
/usr/bin/python3 -I -c 'import boto3; assert boto3.__version__ == "1.40.72"'
