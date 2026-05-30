variable "cluster_name" {
  description = "Name of the EKS cluster"
  type        = string
  default     = "ext-proc-cluster"
}

variable "region" {
  description = "AWS region"
  type        = string
  default     = "us-east-1"
}

variable "kubernetes_version" {
  description = "Kubernetes version for the EKS cluster"
  type        = string
  default     = "1.35"
}

variable "vpc_cidr" {
  description = "CIDR block for the VPC"
  type        = string
  default     = "10.0.0.0/16"
}

variable "ecr_repository_name" {
  description = "Name of the ECR repository to create"
  type        = string
  default     = "ext-proc-filter"
}

variable "docker_image_tag" {
  description = "Tag for the Docker image pushed to ECR"
  type        = string
  default     = "latest"
}

variable "dockerfile_path" {
  description = "Path to the directory containing the Dockerfile (relative to the terraform directory)"
  type        = string
  default     = "../app"
}
