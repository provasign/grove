import requests
import yaml
from markdown_it import MarkdownIt
from requests import Session


def fetch(url):
    r = requests.get(url, timeout=5)
    return yaml.safe_load(r.text)


def session():
    return Session()


def render(text):
    return MarkdownIt().render(text)
